# Capability Verification

Trust is CargoShip's first priority: the tool must do exactly what it says. This
page is the machine-checked ledger of that promise — every user-facing capability
mapped to the **evidence** that proves it, with an honest **status**. It is not
marketing; a claim with no backing evidence does not belong here as "Verified."

**Status legend**

- **Verified** — proven by a test, guard, or the per-release real-AWS
  verification report cited in the Evidence column. CI enforces that every cited
  artifact actually exists (`scripts/ci/check-capabilities.sh`).
- **Experimental** — present in the tree but not wired into the shipping CLI
  (a guard keeps it off).
- **Roadmap** — not built; see [the roadmap](/project/roadmap).
- **Aspirational** — a stated goal we have **not yet measured**. Per the trust
  priority, we do not advertise it as fact until evidence exists.

**Evidence tokens** (checked by CI): `` `test:Name` `` a Go test that must exist;
`` `make:target` `` a Makefile target; `` `script:path` `` a repo script;
`` `cmd:name` `` a CLI command; `` `report` `` the per-release real-AWS
[verification report](/project/verification-reports).

**Where a test runs.** Evidence marked *(emulator)* is an integration test
against the in-process S3 emulator. The command tests (`cmd/cargoship/cmd`)
start the emulator in every run, the per-release real-AWS lane's included, so
they are never real-S3 evidence. *(real S3)* marks a test that lane runs against
real S3, and *(unit)* one that needs no S3.

## Integrity & correctness (priority 1: trust)

| Capability | Status | Evidence |
|---|---|---|
| Byte-exact round-trip: upload → restore preserves bytes | Verified | `` `make:torture` ``, `` `report` ``, `` `test:TestArchiverStage_Process_NoTruncation` `` |
| Writer isolation (#520): upload → restore byte-exact under `writers/<id>/` | Verified | `` `test:TestWriterIsolationRoundTrip` `` (emulator + real S3), `` `report` `` |
| Single-file random access via the 2.1 frame index (one ranged GET) | Verified | `` `test:TestFrameIndexRandomAccess` ``, `` `test:TestSelectiveExtractorFrameRestore` ``, `` `make:torture` `` |
| Data-level integrity check (`verify --deep`: chunk + file + frame) | Verified | `` `cmd:verify` ``, `` `test:TestDeepVerifyFrameIndex` `` |
| Per-frame content integrity — a tampered ranged fetch is rejected before decode | Verified | `` `test:TestFrameChecksumCatchesTamperedRange` ``, `` `test:TestArchiverStage_Process_Frames` `` |
| Open, portable format (2.3) readable with stdlib + zstd only | Verified | `` `test:TestIndependentReader` ``, `` `test:TestSchemaMatchesStructs` ``, `` `test:TestVersionFixturesParseAndValidate` `` |
| True compressed size recorded in the manifest | Verified | `` `test:TestHashingReadCloser_HashesStreamedBytes` ``, `` `test:TestJob_ArchiveCompressedSize` `` |
| Content-Encoding honored for caller-pre-encoded objects | Verified | `` `test:TestTransporterContentEncoding` `` |
| KMS envelope encryption of the manifest | Verified | `` `test:TestEncryptDecryptLargeManifest` `` |
| Readers refuse a plaintext manifest not stored under its data's KMS key (#1560, #1581); plain `verify` warns | Verified | `` `test:TestManifestStorageGuard` ``, `` `test:TestManifestStorageGuard_EachVersionAgainstItsOwnManifest` ``, `` `test:TestReaders_RefuseAPlaintextManifestOverKMSData` ``, `` `test:TestVerifyDeepAndRestore_RefuseAPlaintextManifestOverKMSData` `` |
| A reader refuses a format feature it doesn't know (`required_features`, #1504) | Verified | `` `test:TestLoadRefusesAnUnknownRequiredFeature` ``, `` `test:TestReaders_RefuseAnUnknownRequiredFeature` ``, `` `test:TestFromJSON_RequiredFeatures` `` |
| A new upload never writes over another upload's ID: checked before it writes, and the final manifest is written create-only (#1436, #1515) | Verified | `` `test:TestRefuseUsedUploadID` ``, `` `test:TestUpload_RefusesAnUploadIDInUse` ``, `` `test:TestUploadToS3_CreateOnly` ``, `` `test:TestCreateOnly_AnotherManifestIsStillTaken` ``, `` `test:TestCreateOnly_LostResponseIsOurs` `` |
| A resume refuses another source or destination (#1435) | Verified | `` `test:TestResumeTargetMismatch` `` |
| A copied or moved upload is refused unless `--allow-relocated` (#1426) | Verified | `` `test:TestCopiedUpload_ReadersRefuseAnotherUploadsManifest` ``, `` `test:TestCopiedUpload_AllowRelocatedReadsTheCopysOwnObjects` `` |
| `delete` removes an interrupted upload, or one with no manifest, keeping what another upload names, and refuses while it may be running (#1534, #1563) | Verified | `` `test:TestDelete_RemovesAnInterruptedUpload` ``, `` `test:TestDelete_RemovesAnUploadWithNoManifest` ``, `` `test:TestDelete_NoManifestKeepsWhatAnotherUploadNames` ``, `` `test:TestDelete_RefusesAnInterruptedUploadThatMayBeRunning` ``, `` `test:TestDelete_RefusesAnUploadWithNoManifestThatMayBeRunning` `` |
| `sync` refuses an empty source and a mass deletion (#1450), and a failed sync deletes what it stored (#1563) | Verified | `` `test:TestSync_EmptySourceAfterFilesIsRefused` ``, `` `test:TestSync_EmptySourceAllowed` ``, `` `test:TestSync_DeletionCap` ``, `` `test:TestRunOneSync_EmptySourceRefused` ``, `` `test:TestSync_AFailedSyncDeletesWhatItStored` `` |
| A lost response to the final manifest's write never deletes what the stored manifest names: the run reads the key back, completes when the manifest there is its own, and deletes nothing when it can't tell (#1622) | Verified | `` `test:TestUpload_StoredManifestIsNotCleanedUp` ``, `` `test:TestUpload_UnconfirmedManifestDeletesNothing` ``, `` `test:TestUpload_ManifestNeverStoredIsCleanedUp` ``, `` `test:TestUpload_ServerErrorOnAStoredManifestIsReadBack` `` (faults injected in the client; emulator, and real S3 in the per-release lane, except an encrypted case, which needs the emulator's KMS), `` `test:TestSync_LostManifestResponseKeepsTheVersion` `` (emulator) |
| `delete` aborts the upload's open multipart uploads before it deletes any object, refuses while one is still receiving parts, and fails when an abort is refused (#1616) | Verified | `` `test:TestDelete_AbortsTheUploadsOpenMultipartUploads` ``, `` `test:TestDelete_RefusesAnUploadWithAMultipartUploadReceivingParts` ``, `` `test:TestDelete_AMultipartUploadThatCannotBeAbortedIsReported` `` (emulator) |
| Each resume of an interrupted `upload --incremental` (`upload --resume`, `create upload --resume`, `cargoship resume`) checks the version it builds on, against that version's state when the upload started, and its chain, before it uploads anything; the parent and the version number are checked again just before the manifest is written (#1625, #1740) | Verified | `` `test:TestResume_ChecksTheVersionAnIncrementalBuildsOn` ``, `` `test:TestResume_ComparesTheParentWithItsStateWhenTheUploadStarted` ``, `` `test:TestResume_ChecksTheVersionNumberAgainBeforeTheManifest` ``, `` `test:TestCreateUploadResume_ChecksTheVersionAnIncrementalBuildsOn` ``, `` `test:TestResumes_JudgeTheChainAnIncrementalBuildsOn` `` (emulator) |
| `sync`, a fleet cycle and `upload --incremental` judge the chain they build on as a read does, and refuse a parent manifest the storage guard refuses, naming the opt-out; `upload --incremental` refuses an encryption downgrade from its parent or from HEAD, as `sync` does (#1629, #1652) | Verified | `` `test:TestSync_RefusesToBuildOnAParentTheGuardRefuses` ``, `` `test:TestRunOneSync_RefusesAParentTheGuardRefuses` ``, `` `test:TestUpload_IncrementalRefusesAParentTheGuardRefuses` ``, `` `test:TestUpload_IncrementalRefusesAnEncryptionDowngrade` ``, `` `test:TestUpload_IncrementalNoWeakerThanHead` `` (emulator) |
| `restore` and `browse` make a whole restore's refusals (a file already at the destination, two files to one path) before requesting any Glacier retrieval, and `restore jobs check` makes them before requesting one again (#2128) | Verified | `` `test:TestGlacierPreflight_RefusesBeforeAnyRetrieval` `` (unit), `` `test:TestRestoreCmd_RefusesBeforeAnyRetrieval` ``, `` `test:TestRestoreJobsCheck_RefusesBeforeRequestingAgain` `` (emulator) |
| An upload archives only the file its scan found: a link in a directory below the source root is refused, and so is a file renamed over the scanned one, as a changed file is (#1711) | Verified | `` `test:TestOpenContainedSourceFile_RefusesALinkedDirectory` ``, `` `test:TestArchiverStage_LinkedDirectoryIsNotArchived` ``, `` `test:TestArchiverStage_AFileRenamedOverTheScannedOneIsNotArchived` `` (unit, on the local file system) |
| A destination prefix that cleans to the bucket root (`s3://b/x/..`) or above it is refused, exit 2, before any AWS call, by `upload`, `sync`, `create upload` and `migrate`; a direct upload v0.51.1 stored under a prefix it cleaned is still resumed whole and measured by `budget reconcile` (#2095) | Verified | `` `test:TestDestination_APrefixThatCleansToTheBucketRoot` ``, `` `test:TestDestination_APrefixThatCleansAboveTheBucketRoot` `` (unit), `` `test:TestResume_ADirectUploadAtARootDetourStoredBeforeTheFix` ``, `` `test:TestBudgetReconcile_MeasuresADirectUploadStoredBeforeTheFix2052` `` (emulator) |
| A file that vanishes, is replaced or changes while a run reads it is left out: the run stores and records every other file, writes its manifest without it, names it on stderr and in `--json`'s `skipped_files`, and exits 1; a sync or fleet cycle that left one out keeps its version, and its heartbeat source stays `ok` with a warning. A run that leaves out more than its cap (50%, or sync's `--max-delete-percent`) writes no manifest (#1766) | Verified | `` `test:TestUpload_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne` ``, `` `test:TestSync_AFileThatChangesDuringEachPUTIsLeftOutAndExitsOne` ``, `` `test:TestGhostshipRun_ACycleThatLeavesAFileOutIsAmber` ``, `` `test:TestUpload_LeavesOutFilesThatChangeOrVanishAndRecordsTheRest` ``, `` `test:TestUpload_LeavingOutMoreThanTheCapFailsTheRun` `` (emulator), `` `test:TestArchive_LeavesOutFilesThatVanishAreReplacedOrChangeWhileRead` ``, `` `test:TestDirectUpload_LeavesOutFilesThatVanishOrAreReplaced` `` (unit) |
| A file that changed while a run read it is never stored as read: a chunk checks its size, modification time and status change time after the read (on Windows NTFS's and ReFS's ChangeTime since #2418), and reads it again in a chunk of three or more files; a direct upload sends it again when its status change time changed during the PUT, so a same-size rewrite whose writer set the modification time back is caught (#2200, #2235) | Verified | `` `test:TestArchive_StreamingPathRefusesAFileRewrittenWhileItIsCopied` ``, `` `test:TestArchive_ParallelPathRereadsAFileRewrittenWhileItIsRead` ``, `` `test:TestArchive_ParallelPathRefusesASplitPartRewrittenWhileItIsRead` ``, `` `test:TestDirectUpload_ASameSizeRewriteWithItsMtimeSetBack` ``, `` `test:TestDirectUpload_AChangeEveryPUTNamesItsChangeTime` ``, `` `test:TestStat_AnInPlaceRewriteMovesTheChangeTime_2418` ``, `` `test:TestStatSource_ADedupOriginalRewrittenInPlaceIsSeen_2418` `` (#2309's check), and on Windows `` `test:TestHandleChangeTime_NTFSAndReFSGiveOne_2418` ``, which never skips: NTFS or ReFS giving no ChangeTime fails it, and fails the tests above rather than skipping them (unit, on the local file system, macOS and Windows in Cross-Platform Smoke) |
| Every resume checks that each chunk, or direct-mode file, it would skip is still in S3 at its recorded size, with one listing of the upload per 1,000 objects, and uploads again one that is gone; a write-only fleet writer, whose role can't read data objects, still resumes (#2201, #2270) | Verified | `` `test:TestResumes_ReuploadAChunkThatIsGone` ``, `` `test:TestResume_AWriteOnlyRoleResumes` ``, `` `test:TestResume_AWriteOnlyWriterResumesChunks` ``, `` `test:TestResume_AWriteOnlyWriterResumesDirect` `` (emulator), `` `test:TestAlreadyStored_OneListingForTheUpload` ``, `` `test:TestStoredSize_AListingThatFailsFallsBackToAHead` `` (unit) |
| A resume whose source lacks more of the files the interrupted run stored than its cap allows is refused, exit 1, before it stores or deletes anything, and keeps its state (#2204) | Verified | `` `test:TestResume_RefusesWhenMostStoredFilesAreGone` `` (emulator), `` `test:TestRefuseNoStoredFiles_OverTheCap` `` (unit) |
| A restore compares names the way the destination folds case: on case-insensitive APFS, two names that are one under Unicode case folding (`ſ.txt` and `s.txt`) are refused before anything is written; on Windows, names are grouped by NTFS's uppercase table (#2192) | Verified | `` `test:TestBatchRestore_FoldedNamesOnTheDestination` `` (unit, on the file system it runs on), `` `test:TestCheckOutputCollisions_FoldsCaseAsAPFS` ``, `` `test:TestCheckOutputCollisions_FoldedRenameAcrossVersions` `` (unit), `` `test:TestCheckOutputCollisions_UpcasesAsNTFS` `` (unit, Windows) |
| A file whose path the destination blocks fails before anything is fetched for it, and a restore or `browse` from Glacier or Deep Archive requests no retrieval of a chunk only such files, or files `--skip-existing` keeps, need (#2193, #2234) | Verified | `` `test:TestGlacierPreflight_NoRetrievalForAFileItsDestinationBlocks` ``, `` `test:TestGlacierPreflight_NoRetrievalForAFileSkipExistingKeeps` ``, `` `test:TestBatchRestore_FailsWhatTheDestinationBlocksBeforeFetching` ``, `` `test:TestUnwritableTargets_RefusesWhatTheDestinationBlocks` ``, `` `test:TestSkippedTargets_AsTheExistingFilePolicyKeepsThem` `` (unit) |
| A plaintext manifest that builds on an encrypted version is judged against that version's data key, so readers refuse one stored under another KMS key, the AWS managed `aws/s3` key included (#2232) | Verified | `` `test:TestManifestStorageGuard_APlaintextVersionOverAnEncryptedOne` ``, `` `test:TestManifestStorageGuard_CheckOfAPlaintextVersionOverAnEncryptedOne` `` (unit), `` `test:TestReaders_RefuseAPlaintextHeadUnderTheAWSManagedKey` `` (emulator) |
| No advertised feature is theater; roadmap/simulated code stays off the CLI | Verified | `` `script:scripts/ci/check-no-theater.sh` ``, `` `script:scripts/ci/check-no-dead-imports.sh` `` |

Releases are signed (cosign keyless) with SBOMs and a published per-release
real-AWS verification report — see [Security](/project/security) and
[verification reports](/project/verification-reports).

## Dataset versioning (Beta)

Introduced in v0.31.0 (manifest format 2.2). Marked **Beta**: the model and its
failure-safety are tested, but it is newer than core upload/restore and the
garbage collector has documented first-cut limitations (keep-last-N only;
chunked, unencrypted-manifest datasets), so it has not yet had the same
production soak time.

| Capability | Status | Evidence |
|---|---|---|
| Dataset identity + version ordering (chain-derived, legacy-tolerant) | Beta | `` `test:TestDatasetIDOf` ``, `` `test:TestNextVersion` ``, `` `test:TestSetDatasetInfo` `` |
| Chain resolution: bounded, cycles fail loudly, missing ancestors error | Beta | `` `test:TestResolveEffective_IncrementalChain` ``, `` `test:TestResolveEffective_Cycle` ``, `` `test:TestResolveEffective_MissingAncestor` `` |
| Newest-wins merge + deletion tombstones | Beta | `` `test:TestResolveEffective_ThreeVersionsNewestWins` ``, `` `test:TestResolveEffective_DeleteTombstone` ``, `` `test:TestResolveEffective_DeleteThenReAdd` `` |
| Historical restore by version/date (`restore --version/--as-of`) | Beta | `` `cmd:restore` ``, `` `test:TestSelectDatasetVersion` ``, `` `test:TestResolveSelector` ``, `` `make:torture` `` |
| Dataset diff between two versions | Beta | `` `cmd:dataset` ``, `` `test:TestDiffFiles` `` |
| Chain-aware delete (won't strand a dependent version) | Verified | `` `cmd:delete` ``, `` `test:TestDependentUploads` `` |
| Reference-aware GC (`dataset prune`): mark-sweep by S3Key + verified compaction | Beta | `` `cmd:dataset` ``, `` `test:TestPlanKeepLast` ``, `` `make:torture` `` |
| `verify --deep` checks the files a balance by v0.31.0–v0.51.1 moved out of a compacted version (MISBALANCED, UNRESOLVED), and `balance --repair --execute` points a misbalanced file back at its original chunk; a balance now records each moved file's origin (#1940) | Beta | `` `test:TestVerifyDeep_ChecksTheFilesAnOldBalanceMoved` ``, `` `test:TestBalanceRepair_PointsAMisbalancedFileBackAtItsOriginalChunk` ``, `` `test:TestBalanceRepair_AnUnresolvedFileIsAcceptedOnlyWhenAsked` `` (emulator), `` `test:TestExecuteRebalancing_RecordsEachMovedFilesOrigin` `` (unit) |
| `dataset prune` refuses to drop a file every kept version promises to keep (a full version written without `--track-deletes` left it out) unless `--allow-dropping-files`; a fleet writer whose manifest-cache entry expired checks what the entry names and keeps chaining, and names what a full version would drop (#1757, #1842) | Beta | `` `test:TestPrune_RefusesToDropAFileADatasetKeeps` ``, `` `test:TestRunOneSync_AnExpiredEntryIsRevalidated` ``, `` `test:TestRunOneSync_AnExpiredEntryMissingAnObjectNamesWhatTheFullVersionDrops` `` (emulator), `` `test:TestDroppedFiles_RefusesOnlyAFileNoVersionRecordedDeleted` ``, `` `test:TestUnrecordedDrops_ATombstoneOnAnotherForkExcusesNoCopy` `` (unit) |

## Fleet mode (ghostship)

Shipped in v0.32.0 (see [fleet mode](/enterprise/ghost-ship)). Each agent runs the same
verified incremental-sync + restore engine; the fleet-specific trust claims below are
gated by unit tests, the emulator E2E suite, and the per-release real-AWS round-trip.

::: warning What the real-S3 evidence covers
The per-release real-S3 round-trip writes in the explicit-args layout
(`s3://BUCKET/BASE/writers/<id>/`). A signed-config agent writes at the bucket root
instead ([#958](https://github.com/scttfrdmn/cargoship/issues/958)); signed config,
heartbeats and that layout are covered by unit and emulator tests and by manual
real-AWS runs, not by the per-release report.
:::

| Capability | Status | Evidence |
|---|---|---|
| Writer isolation: own-prefix, delete-free **write-only** IAM (no Delete; Decrypt only through S3) | Verified | `` `test:TestWriterIAMPolicy` ``, real-S3 writer-scoped round-trip (report marker `VERIFICATION_WRITER_ISO`) |
| **Fleet data paths byte-exact on real S3** — concurrent multi-writer isolation, real sync cycles (full → no-change → incremental) under a writer prefix with chain-resolved restore, repeated write-only full syncs, and heartbeat/data coexistence | Verified | `` `make:torture` `` `TestTorture/ghostship_*` — byte-identity by **relative path**, run on the emulator and manually against real S3 ([#654](https://github.com/scttfrdmn/cargoship/issues/654)) |
| Signed config-over-S3: verify + validate + keep-last-good + no silent scope-widening | Verified | `` `test:TestConfigSign_VerifyRoundTrip` ``, `` `test:TestPullSignedConfig_TamperedFails` ``, `` `test:TestGhostshipRun_ConfigPull_KeepLastGood` ``, `` `test:TestGhostshipRun_ConfigPull_RefusesSilentScopeWidening` `` |
| Heartbeat + control-side `fleet status`/`monitor` (stale-writer alert) | Verified | `` `cmd:fleet` ``, `` `test:TestListWriterStatuses` ``, `` `test:TestFleetStatus_ListsWriter` ``, `` `test:TestFleetMonitor_DetectsStale` `` |
| Immutability posture audit (`fleet lock-status`: versioning / Object Lock / abort-MPU) | Verified | `` `cmd:fleet` ``, `` `test:TestAuditBucketImmutability_NoBackstop` ``, `` `test:TestFleetLockStatus_Runs` `` |
| Disaster recovery (`restore --all`, independent of the writer's identity) | Verified | `` `cmd:restore` ``, `` `test:TestGhostshipRun_DisasterRecovery` ``, real-S3 |
| Live IAM minting / scuttle (`init --mint`, `scuttle`) | Verified | `` `test:TestMintWriter_HappyPath` ``, `` `test:TestScuttleWriterIAM_FullTeardown` ``, plus a manual real-IAM smoke (the live path is not CI-testable): mint → **12/12 permission assertions** → real cycle with the minted key → break-glass restore byte-identical → fail-closed re-mint → scuttle + idempotent re-scuttle. See [#655](https://github.com/scttfrdmn/cargoship/issues/655). |
| **Write-only agent guarantee proven against real IAM** — the minted identity can write (create or overwrite) in its own prefix, list it, read its own config and, since v0.51.0, its own manifests by exact name, and nothing else | Verified | Real-IAM smoke [#655](https://github.com/scttfrdmn/cargoship/issues/655): `PutObject` own prefix ✅; **denied** GetObject-own-data, DeleteObject, bucket-wide ListBucket, cross-writer PutObject, DeleteBucket, and PutObject on its own config prefix. That smoke predates the manifest read ([#1561](https://github.com/scttfrdmn/cargoship/issues/1561)); its grant, and the deny on a direct upload's files, are covered by `` `test:TestWriterIAMPolicy` `` and `` `test:TestRunOneSync_ManifestReadPolicyDiffsAgainstS3` `` |
| On Windows, a junction or volume mount point in a watch path is a link: refused without `follow_root_symlink`, and pinned with it. A cycle checks its watch directory again before its scan, after it and before its upload, and stores nothing when a link has appeared on the path or the directory was replaced (#2205, #2206). It reads the directory through one handle, opened as it starts and checked against the pin, so a link put in place after one check and taken away before the next changes nothing it reads (#2273) | Verified | `` `test:TestWatchRoot_Junction` `` (unit, Windows), `` `test:TestFirstLink_ReparsePoints` ``, `` `test:TestResolveRoot_FollowsAJunction` ``, `` `test:TestRootPin_Check` ``, `` `test:TestRunOneSync_RechecksTheRoot` ``, `` `test:TestRootPin_Holds` ``, `` `test:TestRunOneSync_TheScanReadsTheRootItOpened` ``, `` `test:TestRun_ReadsTheRootItHolds` ``, `` `test:TestScanLocalTreeAt_ReadsTheRootItWasGiven` ``, `` `test:TestWalk_ReadsTheDirectoryItOpened` `` (unit, macOS and Windows in Cross-Platform Smoke), `` `test:TestGhostshipRun_AParentSwappedForALinkAfterTheCheckIsRefused` ``, `` `test:TestRunOneSync_TheUploadReadsTheRootItOpened` `` (emulator) |
| `fleet status` shows a writer that hasn't checked in within the stale threshold (`--threshold`, or twice the cycle its heartbeat reports) as `NO (stale)`, as `fleet monitor` judges it, and `--json` gives `stale` (#2207) | Verified | `` `test:TestFleetStatus_AStaleWriterIsntHealthy` `` (emulator), `` `test:TestWriterStatus_StaleAndHealthyAt` ``, `` `test:TestFleetStatusRows_Stale` ``, `` `test:TestRenderFleetTable_StaleWriter` `` (unit) |

## Throughput & scale (priority 2: performance)

| Capability | Status | Evidence |
|---|---|---|
| Multi-prefix sharding (parallel prefixes) | Verified | `` `make:torture` ``, `` `test:TestAdaptiveShardCalculator_CalculateOptimalShardCount_Integration` `` |
| Content-aware compression + Magika detection | Verified | `` `test:TestArchiverStage_AnalyzeChunkContentTypesWithMagika` `` |
| Real congestion control (BBR/CUBIC) moves bytes intact | Verified | `` `make:torture` `` |
| Resumable uploads (skip already-uploaded chunks) | Verified | `` `cmd:resume` ``, `` `test:TestNewResumePipelineConfig_EnablesResume` ``, `` `make:torture` ``. Resume bound files to the wrong chunks until v0.42.0 ([#904](https://github.com/scttfrdmn/cargoship/issues/904)) and dropped encryption until v0.43.0 ([#913](https://github.com/scttfrdmn/cargoship/issues/913)); scripts resume only with `--resume`. |
| Internal throughput benchmarks | Verified | `` `cmd:benchmark` `` |
| **Fastest of the movers tested for many-small-file workloads** — faster than `s5cmd`, `rclone` and `tar`+`aws s3 cp` | Verified (one run, v0.24.5-dev) | Measured 2026-09-11 (one run each, 5000-file 9.9 MB corpus, LA→`us-west-2`): CargoShip **9.7 MB/s** vs s5cmd 2.2 / rclone 0.1 / tar 3.5 — packing avoids per-object latency. Per-file `aws s3 cp` was not measured. On **few-large** files s5cmd is faster (56 vs 47), so this is **not** a blanket claim. See [benchmarks](/reference/benchmarks). `` `script:benchmarks/cargohold/benchmarks.go` ``, `` `script:pkg/s3metrics/s3metrics.go` `` |

## Cost efficiency (priority 3, tied to performance)

| Capability | Status | Evidence |
|---|---|---|
| Cost estimation before upload (`estimate`, in the chosen storage class) | Verified | `` `cmd:estimate` ``, `` `test:TestEstimate_StorageClassDrivesHeadline` ``, `` `test:TestEstimate_SaysItIsUncompressed` `` |
| Budgets & volume quotas refuse an over-limit upload before it writes | Verified | `` `cmd:budget` ``, `` `test:TestEnforceBudgetCaps` ``, `` `test:TestGate_ExistingDataToTheWindowsEndIsCounted` ``, `` `test:TestCheckWindowBudgets_FailsClosed` ``. A cost budget is enforced on its window's projected total since v0.52.0 ([#1475](https://github.com/scttfrdmn/cargoship/issues/1475)) |
| Budget gates on `sync`, `create upload`, `migrate`, `resume` and fleet agents, from the configured store | Verified | `` `test:TestSync_ProjectBudgetGatesAndRecords` ``, `` `test:TestCreateUpload_ProjectBudgetGatesAndRecords` ``, `` `test:TestMigrate_ProjectBudgetGatesAndRecords` ``, `` `test:TestResume_EnforcesBudget` ``, `` `test:TestBudgetStore_GatesEnforceTheConfiguredStore` `` (upload, sync, `ghostship run`; local and S3 stores), `` `test:TestBudgetGate_EnforcesTheConfiguredStore` `` |
| Accrual ledger (new in v0.52.0): each recorded upload has entries that accrue its storage over time, the window's share of it counted; `delete`, `dataset prune` and `scuttle` close them, and an early deletion books the rest of the class's minimum storage duration (#1472, #1473) | Verified | `` `test:TestManager_RecordsAnEntryAfterEachRecord` ``, `` `test:TestAccrualEntry_CostOverWindow` ``, `` `test:TestAccrualEntry_EarlyDeletion` `` (unit), `` `test:TestDelete_ClosesTheUploadsAccrual` ``, `` `test:TestPrune_ClosesWhatItDeletedOfEachVersion` ``, `` `test:TestScuttle_ClosesTheUploadsUnderItsPrefix` `` (emulator) |
| `budget reconcile` checks the ledger against an S3 listing: data deleted outside cargoship is closed and a lifecycle class change booked; it writes nothing without `--apply`, and nothing when a listing fails (#1477) | Verified | `` `test:TestBudgetReconcile_OutOfBandDelete` ``, `` `test:TestBudgetReconcile_ClassTransition` ``, `` `test:TestBudgetReconcile_ListingFailureChangesNothing` ``, `` `test:TestManager_ReconcileWritesOnlyWithApply` `` (unit), `` `test:TestBudgetReconcile_Emulator` `` (emulator) |
| Each S3 budget store keeps its own local mirror, apart from the default local store and from another location's (#1776) | Verified | `` `test:TestNewStoreForSpec_EachS3LocationHasAMirrorOfItsOwn` ``, `` `test:TestS3Store_ServesOnlyItsOwnMirror` ``, `` `test:TestS3AccrualStore_EachLocationKeepsItsMirror` `` (unit), `` `test:TestBudgetStores_ALocalAndAnS3StoreKeepTheirOwnBudgets` `` (emulator) |
| A budget-checked command refuses, exit 2, when the config file sets budgets, which cargoship doesn't read, instead of running with none of them enforced; `--ignore-budget` runs it (#1694). It refuses before it prints anything (#2217) | Verified | `` `test:TestLoadBudgetGate_RefusesBudgetsInTheConfigFile` ``, `` `test:TestLoadBudgetGate_ReadCostControlKeysDontRefuse` `` (unit), `` `test:TestBudgetCheckedCommands_RefuseBudgetsInTheConfigFile` ``, `` `test:TestBudgetCheckedCommands_RefuseConfigBudgetsBeforeAnyOutput` `` (emulator) |
| A `scuttle` of a prefix inside an upload's root closes only what it deleted: the upload's accrual entry stays open on what is left (#2216) | Verified | `` `test:TestScuttle_APrefixInsideAnUploadClosesOnlyWhatItDeleted` `` (emulator), `` `test:TestDeletionRecord_ASweepInsideAnUploadsRootCountsWhatIsLeftOfIt` `` (unit) |
| Recorded cost and the budget gate bill each object they sized at no less than 128 KB in STANDARD_IA, ONEZONE_IA and GLACIER_IR, and charge INTELLIGENT_TIERING's monitoring fee on each object of 128 KB or more (#2198). A v0.52.x save to a shared store erases the entries' record of their small objects ([#2306](https://github.com/scttfrdmn/cargoship/issues/2306)) | Verified | `` `test:TestDirectUpload_RecordsEachObjectAtTheClassMinimum` ``, `` `test:TestDirectUpload_TheGateBillsEachObjectAtTheClassMinimum` `` (emulator), `` `test:TestAccrualEntry_BillsEachObjectAtTheClassMinimum` ``, `` `test:TestManager_RecordsAnUploadsSmallObjects` ``, `` `test:TestEstimateArchivalCost_BillsEachObjectWhenItKnowsThem` `` (unit) |
| A resumed upload is booked, and gated, from its first run's start, with what the interrupted runs stored (#2199). A v0.52.x save to a shared store erases the entries' `resumed` record ([#2306](https://github.com/scttfrdmn/cargoship/issues/2306)) | Verified | `` `test:TestResumes_BookWhatTheInterruptedRunStoredFromItsStart` ``, `` `test:TestResumes_TheGateCountsTheStoredPartFromTheFirstRun` ``, `` `test:TestResume_TheGateCountsWhatTheInterruptedRunStored` `` (emulator), `` `test:TestResumedRun_WhatTheInterruptedRunsStored` ``, `` `test:TestResumedLoad_PricesTheStoredPartFromTheFirstRun` `` (unit) |
| A legacy record adopted into the ledger outside us-east-1 with no Price List price books its overstatement once and accrues at no more than its class's ceiling, and a carried-forward entry's monthly price at no more than STANDARD's; `budget reconcile` says when it couldn't re-price an entry with no location (#2266, #2278) | Verified | `` `test:TestAdoptLegacy_AStagingPricedRecordOutsideUSEast1` ``, `` `test:TestManager_WarnsOfARecordPricedAtItsRegionsBound` ``, `` `test:TestAdoptLegacy_ACarriedEntryAccruesNoMoreThanItsCeiling` ``, `` `test:TestReconcileReport_SaysAnUnlocatedEntryIsntRepriced` `` (unit) |
| Live pricing, with the dated built-in table as a fallback that says so | Verified | `` `test:TestEstimate_LivePricingByDefault` ``, `` `test:TestEstimate_FallbackWarnings` ``, `` `test:TestFallback_ReasonOnEachWarning` ``, `` `script:scripts/ci/check-pricing-fallback-age.sh` `` (fails once the table is 90 days old) |
| `require_live_pricing`: the budget gate refuses the table's prices | Verified | `` `test:TestEnforceBudgetCaps_RequireLivePricing` ``, `` `test:TestCheckLivePricing_FailsClosedOnAnEstimateError` `` |
| Contract pricing (discounts, price overrides) reaches every cost manager (new in v0.49.0) | Verified | `` `test:TestContractPricing_ReachesEveryCostManager` ``, `` `test:TestEstimateArchives_OverrideIsNetAndCustom` ``, `` `test:TestCheck_RetrievalNetOfTheContract` ``, `` `test:TestContractPricing_BadValueStopsEveryCommand` ``, `` `test:TestCostUpload_PricesTheStoredClass` ``, `` `test:TestEstimateMigration_PricesTheClassAndTheChunks` ``, `` `test:TestEstimateSavings_PricerNetOfTheContract` ``, `` `test:TestBenchmarkCompare_AppliesContractPricing` `` (`cost benchmark-compare`, since v0.51.0, [#1449](https://github.com/scttfrdmn/cargoship/issues/1449)) |
| Budgets enforced on net (new in v0.49.0) | Verified | `` `test:TestEnforceBudgetCaps_OnNet` ``, `` `test:TestBudget_EnforcedOnNet` ``, `` `test:TestBudgetStatus_ListNet` `` |
| GDEW egress waiver on the restore and browse data-transfer estimate (new in v0.49.0) | Verified | `` `test:TestContract_EgressWaiver` ``, `` `test:TestEstimateRestoreEgress_GDEW` `` |
| Packing many files into archives → far fewer S3 requests | Verified | `` `make:torture` `` (the pipeline packs; round-trip proves it) |
| **Far fewer S3 requests than per-file movers for many-small-file workloads** | Verified (one run, v0.24.5-dev) | Measured 2026-09-11 (5000-file corpus): **7 requests → $0.00003** vs s5cmd 5000 → $0.025 and rclone 15001 → $0.029 (≈700× fewer requests; competitor counts from CloudWatch, priced by `pkg/s3cost`). A single `tar` blob was cheaper still (4 requests, $0.00002), but can't restore one file without downloading everything. On few-large workloads request counts are negligible for all, so cost is competitive, not ahead; storage is equal on incompressible data. See [benchmarks](/reference/benchmarks). `` `script:pkg/s3cost/cost.go` ``, `` `script:benchmarks/cargohold/cloudwatch.go` `` |

## Experimental / not shipping

| Capability | Status | Evidence |
|---|---|---|
| Multi-region orchestration (`pkg/multiregion`) | Experimental | Off the CLI by design; `` `script:scripts/ci/check-no-dead-imports.sh` `` enforces it stays off until genuinely wired. See [the roadmap](/project/roadmap). |
| Removed / deferred capabilities (central agent+controller, web UI, the legacy per-file archival daemon, …) | Roadmap | [the roadmap](/project/roadmap) |

---

*Maintainers:* when you add a user-facing capability, add a row here with a real
evidence token. CI (`check-capabilities.sh`) checks the tokens in existing rows
but doesn't force a row for a new capability, so add one anyway. When you claim "fastest" or "most cost-efficient,"
it must move from **Aspirational** to **Verified** with a comparative-benchmark
citation, never before.
