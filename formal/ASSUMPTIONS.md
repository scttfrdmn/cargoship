# Assumptions of the correctness contract (M0)

These are the assumptions the claims in [CONTRACT.md](CONTRACT.md) rest on. The
same conventions apply: issue #3131, model version none (M0 comes before any
model), `main` at `238785d31`, and every `file:line` refers to that commit. The lines were checked again at `0e0e7a4ce`, which changes none of the cited files.

Each assumption has exactly one tag:

- **enforced.** A check in the code makes it hold, at the `file:line` given.
  Nothing has proved the check correct. The code is the evidence, and a test is
  named where one exists.
- **tested.** No single check makes it hold, but the test named exercises it. A
  test is labelled with the layer it runs against: unit, emulator (the
  in-process S3 emulator) or real S3, following the convention in
  `docs/project/verification.md`.
- **external.** A property of S3, KMS, the operating system, the Go runtime, a
  cryptographic primitive, or the operator, which CargoShip relies on and
  doesn't check. Each entry says what is assumed.
- **UNTIED.** The contract needs it, but no code makes it hold, no test
  exercises it, and no external system documents it. These are listed first.

"Used by" names the claims whose statement depends on the assumption. CS-04 rests on the same assumptions as CS-03 and is not listed separately.

## UNTIED

| ID | Assumption | Why it is untied | Used by |
|---|---|---|---|
| A-U-01 | At most one process writes an upload ID's keys at a time, across every user state directory and every host. | The lock is per user state directory: `<id>.lock` in `GetStateDir()`, which is `$HOME/.cargoship/state` (`pkg/pipeline/one_run.go:36-47`; `pkg/resume/lock.go:118`; `pkg/resume/state.go:33-38`). Two users, `sudo` with another HOME, or two containers on one host don't exclude each other, and neither do two hosts. Their runs of one upload ID write the same data keys (`pkg/pipeline/archiver.go:997-1012`). No test runs two state directories. Fencing is #3112. | CS-06, CS-07, CS-08, CS-10 |
| A-U-02 | A write that S3 hasn't answered within a quiet period never lands after it. `cargoship delete` waits 5 minutes after an interrupted upload's partial manifest was saved (`cmd/cargoship/cmd/delete.go:3400`), and 15 minutes with no write for an upload that saved none (`cmd/cargoship/cmd/delete.go:3733`). A resume's sweep has no quiet period for data objects. It deletes a data object no manifest names when S3 dates it before the resume started (`pkg/pipeline/resume_sweep.go:102-109`; `sweepCutoff`, `:417-422`). Its 15-minute quiet period applies only to aborting multipart uploads (`:29`, `:110-112`). | S3 documents no bound on when a request whose response was lost can still be applied. The delete periods are chosen values. No quiet period excludes a stopped run's PUT that lands late. The sweep's cutoff keeps the object such a PUT stores after the resume started, but it is then named by no manifest, and at a key the resume also stored it replaces the resume's object. No test has a write land after a quiet period or after the cutoff: the late-landing test (`TestUpload_UnansweredManifestWriteThatLandsLateKeepsItsData`) checks the run that sent the write, not a later `delete` or sweep. | CS-07, CS-08, CS-10 |
| A-U-03 | A manifest has one JSON decoding: no object holds a key twice, or two keys that differ only in case, so every reader (CargoShip, an independent reader, a model) reads the same fields. | `FromJSON` uses `encoding/json` (`pkg/manifest/manifest.go:1337`), whose `Unmarshal` accepts a duplicate key (the last one wins) and matches field names without regard to case. No check refuses either, and no test covers it. So `{"required_features":["x"],"REQUIRED_FEATURES":[]}` passes `checkRequiredFeatures` (`:1346`, `:1462`). Strict decoding is #3208. | CS-02, CS-13, CS-15 |
| A-U-04 | The emulator's conditional `PutObject` behaves like S3's: `If-None-Match: *` stores nothing over an existing object and answers 412, a concurrent conditional write can be answered 409, and `If-Match` stores nothing over a changed object. | The emulator tests of the final write and its read-back rely on it (for example `pkg/pipeline/unanswered_manifest_3136_integration_test.go`, `pkg/pipeline/manifest_write_rejected_1622_integration_test.go`). The one real-S3 test of a condition, `TestRealAWS_PruneCompactionBacksUpWithAConditionalCopy` (`cmd/cargoship/cmd/prune_backup_realaws_3151_integration_test.go:86`), covers `CopyObject`, not `PutObject`. | CS-06, CS-07 |
| A-U-05 | Between the listing a prune, delete or balance plans from and the end of its deletes, no version of the dataset is published, and no interrupted upload in it is resumed. | Detected afterwards, not prevented: a version published during the deletes is named once they are done (`cmd/cargoship/cmd/removed_needed_3139.go:169-195`; #3139). The fence is #3112 and #3134. | CS-10 |

## External

### S3

| ID | Assumption | Used by |
|---|---|---|
| A-S3-01 | **Strong read-after-write consistency.** Once a `PutObject` or `DeleteObject` succeeds, every later `GetObject`, `HeadObject` and `ListObjectsV2` sees it. S3 has documented this since December 2020. | CS-06, CS-07, CS-10 |
| A-S3-02 | **Create-only writes.** A `PutObject` with `If-None-Match: *` stores the object only if no object is at the key. The check and the store are atomic against concurrent writes to the key. S3 answers 412 when an object exists, and may answer 409 to one of two concurrent conditional writes. | CS-06 |
| A-S3-03 | **Durability and transport.** An object a `PutObject` stored keeps the bytes the request carried until it is deleted or expires. The bytes stored are the bytes the client sent: for chunk uploads this rests on TLS, since the SDK's request checksum is turned off (`pkg/pipeline/s3_multiprefix_uploader.go:154-155`, #522), and an upload doesn't read its chunks back. A difference is caught only by a later `verify --deep`, or a restore with verification on, against the recorded SHA-256 (CS-11). A plain `verify` doesn't download the stored objects or recompute their checksums (`cmd/cargoship/cmd/verify.go:434`). | CS-03, CS-06 |
| A-S3-04 | **Lost and refused requests.** A request whose response was lost can still be applied, at a time S3 doesn't bound (see A-U-02). An attempt S3 answered with a 4xx other than 409 or 412, or with 501, stored nothing and can't store anything later. | CS-07 |
| A-S3-05 | **ETags.** The ETag S3 returns for a stored object stays the same until the object changes, and a `PutObject` with `If-Match` on it stores nothing once the object has changed. | CS-06 |
| A-S3-06 | **Listings.** A listing reports each object's key, size and ETag as they are stored. | CS-08 |
| A-S3-07 | **Deletes.** A `DeleteObject` or `DeleteObjects` removes only the keys it names. The bucket has versioning and Object Lock off, so a delete removes the object and leaves no older version at the key, and an overwrite leaves none either. This is part of profile P (element P8), and an operator's choice that the code doesn't check. `cargoship fleet lock-status` rates versioning that is off as Critical and recommends versioning plus Object Lock (`pkg/fleet/immutability.go:137-158`). A fleet that follows that remediation is **outside P** (CONTRACT.md G-12). CargoShip deletes by key only, and no delete in `pkg/` or `cmd/` names a version ID. So on such a bucket each delete leaves the object as a noncurrent version behind a delete marker, still stored and billed. A delete that named a locked version would fail. | CS-08, CS-10 |
| A-S3-08 | **Archived storage classes.** An object in GLACIER or DEEP_ARCHIVE that hasn't been restored can't be read, and S3 says so with 403 `InvalidObjectState`, which deep verify reports as `archived` (`pkg/manifest/deep_verify.go:78-90`). | CS-11 |
| A-S3-09 | **No other writer.** No other principal and no lifecycle rule writes, overwrites or deletes an upload's keys (profile element P8). This is the operator's obligation. `cargoship lifecycle` can install a rule that deletes every object after 2555 days, and its description says so (`pkg/aws/lifecycle/manager.go:151`, `:225-234`). | CS-03, CS-06, CS-08, CS-10, CS-14 |

### KMS

| ID | Assumption | Used by |
|---|---|---|
| A-KMS-01 | **Key availability.** The KMS key that sealed a manifest, or encrypted its data with SSE-KMS, stays enabled and is not scheduled for deletion. The reader has `kms:Decrypt` on it. | CS-03, CS-15 |
| A-KMS-02 | **Encryption context.** KMS refuses a `Decrypt` whose encryption context differs from the one the data key was encrypted under, so an identity-bound manifest (`binding_version` 1 or later) opens only as the upload it was sealed for (`pkg/encryption/kms.go:219-227`). | CS-13 |

### Operating system, file system and Go runtime

| ID | Assumption | Used by |
|---|---|---|
| A-OS-01 | **Change visibility.** A write to an open file changes its size, its modification time or its status-change time, as `fstat` reports them, by an amount the file system's time granularity can show. A change finer than that granularity can go unseen, as the code says (`pkg/pipeline/archiver.go:685-686`). | CS-01 |
| A-OS-02 | **File identity.** A file opened by name below a held directory, and then `fstat`ed, is the file the scan found if and only if its device and inode numbers match. A rename over the path between the scan and the open changes them. | CS-01 |
| A-OS-03 | **Atomic rename.** `rename(2)` within one directory replaces the destination atomically: a reader sees the old file or the new one, never part of either. Restore does not `fsync` the directory, so whether the rename survives a crash depends on the file system. | CS-12 |
| A-OS-04 | **File sync.** After `fsync` on a file returns success, its content survives a crash. | CS-12 |
| A-OS-05 | **`os.Root` containment.** Go's `os.Root` resolves every path below its root and refuses a path that would leave it, including through a symbolic link, on every platform CargoShip ships. | CS-12 |
| A-OS-06 | **Destination name rules.** The restore's probes report the destination file system's real rules for case, Unicode normalization and short names. When a probe fails, the restore assumes the stricter rule. | CS-12 |
| A-OS-07 | **Edits are visible to size and modification time.** A file whose content changed since a previous version has a different size or modification time. This is false for a tool that writes the same number of bytes and sets the time back. The limitation is documented (`docs/guides/sync.md:244-246`; #678). | CS-01, CS-08 |
| A-OS-08 | **Frozen source.** For a whole-tree snapshot claim only: nothing writes to the source for the whole run, as with a file-system snapshot. The operator arranges it, and CargoShip doesn't detect whether it holds. | CS-01 (f) |

### Cryptography

| ID | Assumption | Used by |
|---|---|---|
| A-CRY-01 | **SHA-256.** No one can find two byte strings with the same SHA-256 digest, or a second string with a given string's digest. This is a computational assumption, not a certainty. | CS-03, CS-08, CS-11, CS-14 |
| A-CRY-02 | **AES-GCM.** AES-GCM, as the manifest encryption uses it (`pkg/encryption/kms.go:50-53`), refuses a ciphertext or additional authenticated data that was changed, given a nonce that is never reused under one data key. | CS-02, CS-13 |

## Enforced by the code

### Writing a version (A-W)

| ID | Assumption | Where | Tests | Used by |
|---|---|---|---|---|
| A-W-01 | An entry is recorded only after the `PutObject` of its object succeeded. | `pkg/pipeline/s3_multiprefix_uploader.go:505-560`; `pkg/pipeline/direct_uploader.go:579-588` | (emulator) `TestRoundTripProperty`, `pkg/pipeline/roundtrip_property_test.go:54` | CS-06 |
| A-W-02 | The final manifest is written only once every chunk job succeeded, the scan completed, the skip cap passed, and the run wasn't cancelled. | `pkg/pipeline/pipeline.go:1315-1374` | (emulator) `TestUpload_LeavingOutMoreThanTheCapFailsTheRun`, `pkg/pipeline/skipped_files_1766_integration_test.go:383` | CS-06 |
| A-W-03 | Every final-manifest write is create-only (`If-None-Match: *`). | `pkg/pipeline/pipeline.go:1511`, `:1520`; `pkg/manifest/write_once.go:146`, `:351`; a deletion-only sync version, `cmd/cargoship/cmd/sync_deletions.go:79` | (unit) `TestCreateOnly_LostResponseIsOurs`, `pkg/manifest/write_once_lost_response_test.go:111` | CS-06 |
| A-W-04 | A failed final-manifest write is settled by reading the key back. It counts as this run's only if the stored bytes equal the bytes sent. | `pkg/pipeline/pipeline.go:1712-1729`; `pkg/manifest/write_once.go:394-412`, `:472` | (emulator) `TestUpload_ServerErrorOnAStoredManifestIsReadBack`, `pkg/pipeline/manifest_write_rejected_1622_integration_test.go:168` | CS-06 |
| A-W-05 | A write counts as refused only if every attempt was refused (a 4xx other than 409 or 412, or a 501) or none was sent. Nothing at the key after an attempt that wasn't refused is unknown, not refused. | `pkg/pipeline/write_attempts.go:59-67`, `:163-169`; `pkg/pipeline/pipeline.go:1849-1872` | (unit) `TestWriteAttempts`, `pkg/pipeline/write_attempts_test.go:122`; (emulator) `TestUpload_ManifestWriteAnsweredWithAServerErrorThenRefusedIsUnconfirmed`, `pkg/pipeline/unanswered_manifest_3136_integration_test.go:155` | CS-07 |
| A-W-06 | A conditional manifest write that the store answers 501 fails. Nothing is then sent without its condition. | `pkg/manifest/write_once.go:387-389` | (unit) `TestConditionalWrites_FailClosedOnAStoreWithout`, `pkg/manifest/conditional_writes_3138_test.go:99` | CS-06 |
| A-W-07 | A manifest rewrite is conditional on the ETag its read got, and fails if the read got none, was of another bucket, or was of a key a reader doesn't try after the key written. | `pkg/manifest/write_once.go:295-322` | (unit) `TestCompactionUnguarded`, `cmd/cargoship/cmd/rewrite_no_etag_3150_test.go:20`; (emulator) `TestIfUnchanged_AConditionThatCantApplyFails`, `pkg/manifest/condition_applies_2090_integration_test.go:22` | CS-09, CS-10 |
| A-W-08 | A run whose publication is unknown or competing deletes nothing and keeps its resume state. | `pkg/pipeline/pipeline.go:495`, `:1787-1789`, `:1810` | (unit) `TestManifestWriteFailed`, `pkg/pipeline/manifest_write_failed_test.go:89`; (emulator) `TestUpload_UnansweredManifestWriteThatLandsLateKeepsItsData`, `pkg/pipeline/unanswered_manifest_3136_integration_test.go:99` | CS-07 |
| A-W-09 | A failed run's cleanup first checks every final-manifest key of the upload with `HeadObject`. It deletes nothing if one is stored or if the check fails. | `pkg/pipeline/pipeline.go:2879`; `pkg/pipeline/one_run.go:123-153`; `pkg/manifest/final_stored.go:27-37` | (emulator) `TestCleanup_DeletesNothingWhenTheFinalManifestCantBeChecked`, `pkg/pipeline/one_run_per_upload_3137_integration_test.go:283` | CS-07 |
| A-W-10 | One run per upload per user state directory: a run holds an exclusive lock on its upload ID for the command's lifetime, taken before it stores anything, and `delete` takes the lock too. The lock is `<id>.lock` in `$HOME/.cargoship/state`, so it excludes only runs that share a HOME. Two users, `sudo` with another HOME, two containers on one host, or two hosts are not excluded (A-U-01). | `pkg/pipeline/one_run.go:36-47`; `pkg/resume/lock.go:118`; `pkg/resume/state.go:33-38` | (emulator) `TestUpload_ASecondRunOfAnUploadOnThisMachineIsRefused`, `pkg/pipeline/one_run_per_upload_3137_integration_test.go:243` | CS-06, CS-07, CS-08 |
| A-W-11 | An `--encrypt-manifest` upload whose manifest can't be encrypted fails. It never stores the manifest in plaintext instead. | `pkg/pipeline/pipeline.go:1498-1517` | none found | CS-06 |
| A-W-12 | Before the final write, the manifest drops the entries the run left out, those a resume didn't find in its scan, and the chunks no stored file is bound to. | `pkg/pipeline/pipeline.go:1441-1467` | (unit) `TestArchive_LeavesOutFilesThatVanishAreReplacedOrChangeWhileRead`, `pkg/pipeline/skipped_files_1766_test.go:112` | CS-06 |

### Capture (A-C)

| ID | Assumption | Where | Tests | Used by |
|---|---|---|---|---|
| A-C-01 | The scan emits regular files only. Symbolic links, FIFOs, sockets, device nodes and the temporary files of a stopped restore are skipped, named and counted. | `pkg/pipeline/scanner.go:584`, `:663-695`, `:527-569` | (unit) `TestScanner_MixedTreeWarnsAboutEachSymlink`, `pkg/pipeline/scanner_symlink_test.go:115`; FIFOs, sockets and devices: none named in this review | CS-01 |
| A-C-02 | A file is opened by the identity the scan found. One replaced at its path is left out as `replaced`. | `pkg/pipeline/source_open.go:70-100` | (unit) `TestArchive_LeavesOutFilesThatVanishAreReplacedOrChangeWhileRead`, `pkg/pipeline/skipped_files_1766_test.go:112` | CS-01 |
| A-C-03 | Each read is checked with `fstat` before and after it, on size, modification time and status-change time. A changed file is left out as `changed`: the archiver's parallel path first reads it again, up to 3 reads in all, and its streaming path can't. A direct upload's file is checked the same way. | `pkg/pipeline/archiver.go:622-646`, `:687-697`; `pkg/pipeline/direct_uploader.go:729-743` | (unit) `TestArchive_StreamingPathRefusesAFileRewrittenWhileItIsCopied`, `TestArchive_ParallelPathRereadsAFileRewrittenWhileItIsRead`, `pkg/pipeline/torn_read_2200_test.go:179`, `:398` | CS-01 |
| A-C-04 | A read that fails for any reason other than vanished, replaced or changed fails the run. | `pkg/pipeline/skipped_files.go:76-79` | (unit) `TestSkipFor_FailsTheRunForOtherErrors`, `pkg/pipeline/skipped_files_1766_test.go:288` | CS-01 |
| A-C-05 | A run whose omissions exceed the skip cap publishes nothing. The cap is 50 %. A `sync`, a `ghostship run` watch path or an `upload --incremental` can set it with `--max-delete-percent`, and 100 turns it off. A plain `upload` can't change it. | `pkg/pipeline/skipped_files.go:305`, `:335-351`, `:362-390`; `pkg/manifest/sync.go:1140`; `cmd/cargoship/cmd/upload.go:1407-1412`, `:2151`, `:4132-4144` | (emulator) `TestUpload_LeavingOutMoreThanTheCapFailsTheRun`, `pkg/pipeline/skipped_files_1766_integration_test.go:383` | CS-01 |
| A-C-06 | A run whose scan fails publishes nothing. A name that isn't valid UTF-8 fails the scan. | `pkg/pipeline/pipeline.go:1326-1333`; `pkg/pipeline/scanner.go:701-708` | (unit) `TestScanner_RefusesNonUTF8Names`, `pkg/pipeline/scanner_utf8_test.go:48` | CS-01 |

### Reading (A-R)

| ID | Assumption | Where | Tests | Used by |
|---|---|---|---|---|
| A-R-01 | A reader refuses a manifest that requires a format feature it doesn't know, or is of a newer major version, as `encoding/json` decodes it. A version whose major number doesn't parse is **accepted** (`pkg/manifest/manifest.go:1552-1553`). A duplicate or case-variant key can hide either field (A-U-03; #3208). | `pkg/manifest/manifest.go:1343`, `:1346`, `:1462-1490`, `:1546-1559` | (unit) `TestFromJSON_RequiredFeatures`, `pkg/manifest/required_features_1504_test.go:36` | CS-02, CS-13 |
| A-R-02 | A reader refuses a manifest whose entry counts exceed the safety limits. | `pkg/manifest/manifest.go:1351`; `pkg/manifest/limits.go:117-125` | (unit) `TestValidateManifestCounts`, `pkg/manifest/limits_test.go:121` | CS-02 |
| A-R-03 | A manifest read as upload X must record upload ID X, unless the command was given `--allow-relocated`. | `pkg/manifest/source.go:159-164` | none named in this review | CS-02 |
| A-R-04 | Chain resolution refuses a cycle, a chain deeper than 10,000 versions, a missing ancestor, and an ancestor that records another upload ID or dataset ID. An ancestor that records no dataset ID is followed (`pkg/manifest/effective.go:125-128`). | `pkg/manifest/effective.go:21`, `:129-176` | (unit) `TestResolveEffective_Cycle`, `TestResolveEffective_MissingAncestor`, `TestResolveChain_AncestorRecordsAnotherUploadID`, `pkg/manifest/effective_test.go:175`, `:185`, `:197`; `TestResolveChain_AncestorOfAnotherDataset`, `pkg/manifest/chain_dataset_test.go:18` | CS-02, CS-09 |
| A-R-05 | A checksum algorithm other than sha256 makes a digest unverifiable, and restore fails the file. Restore also takes an empty algorithm as sha256, and deep verify reports an empty one as unverifiable. | `pkg/manifest/manifest.go:80-83`; `pkg/manifest/batch_restore.go:590`, `:4575`; `pkg/manifest/deep_verify.go:1344-1353` | (unit) `TestBatchRestore_UnknownAlgorithm_FailsClosed`, `pkg/manifest/batch_restore_test.go:776`; `TestDeepVerify_UnknownAlgorithm_Unverifiable`, `pkg/manifest/deep_verify_test.go:141` | CS-03, CS-11 |
| A-R-06 | With verification on, restore checks a file's own SHA-256 before it publishes the file at its final name, and a frame's SHA-256 before it decodes the frame. A file with no SHA-256 of its own is held until its chunk's digest is proved. An entry with no digest at all, and no covering chunk or frame digest, is restored unchecked (`pkg/manifest/batch_restore.go:587`, `:4571`). | `pkg/manifest/batch_restore.go:585-604`, `:4569-4585`, `:4946-4997` | (emulator) `TestRoundTripProperty`, `pkg/pipeline/roundtrip_property_test.go:54` | CS-03 |
| A-R-07 | A restore writes only below its destination: each path is checked lexically, opened through `os.Root`, and refused if a parent or the leaf is a symbolic link. | `pkg/manifest/batch_restore.go:620-660`, `:742-753`, `:810-840` | (unit) `TestBatchRestore_TraversalIsContained`, `TestBatchRestore_SymlinkedParentDirect`, `pkg/manifest/batch_restore_test.go:947`, `:1339` | CS-12 |
| A-R-08 | A restore writes each file to a temporary name, syncs it, and renames it into place. A failure removes the temporary file and leaves the destination as it was. | `pkg/manifest/batch_restore.go:1164-1260` | (unit) `TestBatchRestore_FailedRestoreKeepsExistingFile`, `TestAtomicFile_AbortAndCommit`, `pkg/manifest/restore_atomic_test.go:58`, `:105` | CS-03, CS-12 |
| A-R-09 | By default a restore over an existing file is refused, and a restore whose entries would land on one name is refused before anything is written. | `pkg/manifest/batch_restore.go:472-476`, `:2484-2486` | (unit) `TestBatchRestore_CaseOnlyCollision`, `pkg/manifest/restore_collision_test.go:75` | CS-12 |
| A-R-10 | A deep verify passes only with no `mismatch`, `missing`, `unverifiable` or `archived` result. A chunk-covered file is reported as `covered-by-chunk`, not `ok`. | `pkg/manifest/deep_verify.go:161-163`, `:1871-1881` | (unit) `TestDeepVerifyPassed`, `cmd/cargoship/cmd/verify_verdict_test.go:14` | CS-11 |

### Destructive operations (A-D)

| ID | Assumption | Where | Tests | Used by |
|---|---|---|---|---|
| A-D-01 | A prune deletes only object keys that no kept version's view references, as of its plan. | `pkg/manifest/prune.go:546-560` | (unit) `TestPlanKeepLast`, `pkg/manifest/prune_test.go:36` | CS-10 |
| A-D-02 | A delete refuses a version that other versions depend on, unless the command was given `--allow-dependents`. | `cmd/cargoship/cmd/delete.go:3132-3163`; `pkg/manifest/effective.go:182` | (unit) `TestDependentUploads`, `pkg/manifest/effective_test.go:216` | CS-10 |
| A-D-03 | After publishing, a run deletes only objects its manifest doesn't name: its partial manifest, the chunks it replaced, and the objects of files it left out. A resume's sweep also deletes the data objects a stopped run left that no manifest names, when S3 dates them before the resume started. No quiet period applies to those data objects; the sweep's 15-minute quiet period applies only to aborting multipart uploads. A late PUT is not excluded (A-U-02). | `pkg/pipeline/pipeline.go:1543-1555`; `pkg/pipeline/resume_sweep.go:29`, `:102-112`, `:417-422` | (emulator) `TestSweep_TheCutoffIsS3sClock`, `pkg/pipeline/resume_sweep_clock_2203_integration_test.go:105` | CS-10 |
| A-D-04 | A compaction backs up the manifest it rewrites with a conditional copy before rewriting it. | `cmd/cargoship/cmd/dataset.go:1545-1552` | (real S3) `TestRealAWS_PruneCompactionBacksUpWithAConditionalCopy`, `cmd/cargoship/cmd/prune_backup_realaws_3151_integration_test.go:86` | CS-10 |

## Tested

| ID | Assumption | Tests | Used by |
|---|---|---|---|
| A-T-01 | Storing a file direct or in a chunk doesn't change the bytes or the paths a restore gives. Not tested across shard strategies, frame sizes or compression levels. | (emulator) `TestRoundTripProperty`, `pkg/pipeline/roundtrip_property_test.go:54`, direct and chunked cases | CS-05 |
| A-T-02 | The tar, zstd and gzip encoders and decoders CargoShip uses give back the bytes they were given, including a frame's span of the decoded stream. | (emulator) `TestRoundTripProperty`, `pkg/pipeline/roundtrip_property_test.go:54`; (unit) `TestDeepVerify_FrameUncompressedSpans`, `pkg/manifest/frame_span_test.go:39` | CS-03, CS-05 |
| A-T-03 | The documented format is enough for a reader that shares no code with CargoShip to restore an archive. Not yet tested against archives that released binaries wrote (#3122). | (unit) `TestIndependentReader`, `pkg/manifest/independent_reader_test.go:27` | CS-15 |
| A-T-04 | The merge of a chain gives each path from the newest version that mentions it, removes a tombstoned path, and lets a later version add the path again. | (unit) `TestResolveEffective_IncrementalChain`, `TestResolveEffective_ThreeVersionsNewestWins`, `TestResolveEffective_DeleteTombstone`, `TestResolveEffective_DeleteThenReAdd`, `pkg/manifest/effective_test.go:27`, `:89`, `:109`, `:150` | CS-09 |
