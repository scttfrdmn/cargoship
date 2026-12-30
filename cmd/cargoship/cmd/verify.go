package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// NewVerifyCmd creates the 'verify' command for dataset integrity verification
func NewVerifyCmd() *cobra.Command {
	var (
		bucket   string
		prefix   string
		uploadID string
		region   string
		quick    bool
		verbose  bool
		deep     bool

		allowRelocated bool         // #1426
		trustPlaintext bool         // #1560
		trustKeys      manifestKeys // #2300
	)

	cmd := &cobra.Command{
		Use:   "verify [s3://bucket/prefix/uploads/upload-id ...]",
		Args:  cobra.ArbitraryArgs, // #1646: each URL is verified
		Short: "Check an upload's manifest; with --deep, re-read and re-hash its stored data",
		Long: `Verify the integrity of a CargoShip upload, at one of three depths.

By default, verify checks the manifest. It downloads the manifest and runs its
validation: the version and metadata are present, and the shard counts, chunk
and file references, file counts and size totals agree. It also reports which
checksums the manifest records: each chunk's, either for the whole object or,
for a framed chunk, one per frame, and each file's own. It warns only about
data --deep would have no checksum to check. It does NOT read the stored data.
For a plaintext manifest it HEADs a few of the data objects it names, up to
three of a version's, to see how they are stored (see below). When S3 has no
object at a key it HEADs, nor at any other key a read looks for that object
at, verify names the key and fails: restore can't read the object. A HEAD S3
refuses proves nothing, since S3 refuses a HEAD of a missing object to a
caller without s3:ListBucket, so that check is "not checked". Only --deep
reads every object, so a pass can't detect every chunk that is missing, nor
one that is corrupted or replaced in S3. A pass means the manifest is
consistent, not that the data is intact.

--deep checks the data. It downloads every stored object, recomputes its
SHA-256 and compares it with the checksums recorded at upload time, then reads
each chunk's files and checks each one. This is the check that proves the bytes
in S3 are the bytes that were uploaded. It costs GET requests and the egress of
the whole upload, and an object in GLACIER, DEEP_ARCHIVE or an
INTELLIGENT_TIERING archive tier has to be restored before it can be read.

--quick checks less than the default: the manifest's version, metadata and
shard counts only. It can't be combined with --deep (exit 2).

A direct upload stores each file as its own object, with no chunks or shards.
Its manifest records each file's SHA-256 checksum. The default check reports
how many files have one, and --deep downloads each file's object and checks it
against it.

For a version written by sync, verify validates each version of the chain, and
--deep verifies the merged dataset that version restores.

--deep also checks the files a balance of a release from v0.31.0 to v0.51.1
moved, in each version's manifest as stored (#1940). Such a balance of a
version prune compacted could store another version's bytes under a file's
name (#1930), under a digest of the chunk it built, so with no per-file
checksum the checks above pass it. Each such file is judged first by when it
was balanced against the compaction, from the backup prune leaves beside the
version it compacts, its manifest from before: when the backup names the
file's chunk, the balance came first, while the version was plain, and the
file is clean. A merged version's balance is judged by that version's backup.
Then by the mark
a balance of v0.52.0 or later stores on its chunks, then by its content: its
per-file checksum, or its copy in the chunk it came from. A file whose bytes
aren't its own is MISBALANCED, and one at risk that nothing vouches for is
UNRESOLVED: either fails --deep. balance --repair points each MISBALANCED
file whose original chunk still holds its own bytes back at that chunk, and
marks the version checked. Until then, dataset prune and delete refuse such
a version (since v0.54.0; older releases don't). Don't otherwise balance it
either: that can remove those chunks. For a file it can't repair, if the
source still holds it, sync --force stores a full version with its own
bytes; if the bucket has S3 Versioning, the manifest's noncurrent version
from before the balance names the original chunks. One whose order can't be
told (the backup is gone, archived, or can't be read) and that nothing
vouches for is a warning, and prune and delete refuse its version without
--accept-unresolved; an archived backup is named, to restore with S3
RestoreObject. The files a version's mark records as accepted unresolved,
by balance --repair --accept-unresolved or a prune's compaction, are a
warning too. An incremental version that names only its own chunks
costs no request. Else this costs two HEADs, and a GET of each one stored, of
the backup of each upload such a file's chunk is under: one at
<prefix>/uploads/, one at <prefix>//uploads/ (/uploads/ at a bucket root),
where a prune before v0.52.0 left the backup of a version a release before
v0.44.0 stored there. It also costs a HEAD of each such chunk the order
doesn't clear, and a GET of the chunks a file the mark doesn't clear either is
compared in. Chunks are read where restore reads them; one at a
<prefix>//uploads/ key is asked for at <prefix>/uploads/ first.

An encrypted manifest (--encrypt-manifest) is authenticated; nothing
authenticates a plaintext one. When an upload's data is stored under a KMS key
and its manifest, or one of its version chain's, is plaintext, --deep also
checks that each such manifest object is stored under the key of the data it
decides, as CargoShip has stored it since v0.44.0: its own data, or for a
version that stores none, the version before it's. One stored without the key
may have replaced an encrypted manifest, so --deep fails. A manifest written
before v0.44.0 can't be checked this way and gets a warning.
--trust-plaintext-manifest accepts one you know is genuine. Without --deep,
verify reads no data, so it can't refuse the manifest. It reads how the data
is stored, with HEADs of up to three of each version's data objects, from the
version read down its chain until one is under a KMS key, and warns when
--deep would refuse the manifest read.

Give several upload URLs and verify checks each of them in turn, all of them
whatever any one finds, and fails if any does. An upload given twice is
verified once, with a warning. Every URL is parsed before any upload is read.
--bucket, --prefix and --upload-id apply to each URL, and one that disagrees
with a URL is a usage error.

Examples:
  # Check the manifest (fast: reads no stored data)
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Re-read and re-hash the stored data
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --deep

  # The same upload, addressed with flags
  cargoship verify --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # Metadata and shard counts only
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --quick

  # Verbose output with detailed errors
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --verbose

  # Two uploads, each checked
  cargoship verify s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 s3://my-bucket/cargoship/uploads/20261202-e5f6a7b8c9d0e1f2

Exit Codes:
  0 - All checks passed
  1 - Verification failed (errors found, in any upload given)
  2 - Usage error (no bucket or upload ID, an invalid S3 URL, an unknown flag)
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// The S3 URL arguments (Issue #98) or the flags, parsed the way info,
			// list and delete parse them (#1210). #1646: every URL is verified,
			// not just the first, and all are parsed before any is verified.
			targets, err := resolveUploadTargets(args, bucket, prefix, uploadID)
			if err != nil {
				return err
			}
			targets = onceEach(slog.Default(), targets, uploadKey, func(t uploadTarget) string { return t.url })

			// verifyOne verifies one upload. Its parameters stand in for the
			// flags of the same names, which resolveUploadTargets applied.
			verifyOne := func(bucket, prefix, uploadID string) error {
				// Load AWS config
				cfg, err := loadAWSConfig(ctx, region, bucket)
				if err != nil {
					return fmt.Errorf("failed to load AWS config: %w", err)
				}

				s3Client := newS3Client(cfg)
				kmsClient := newKMSClient(cfg, s3Client, bucket)

				// Download the manifest, decrypting it when the upload used
				// --encrypt-manifest. DownloadFromS3WithDecryption transparently
				// handles both plaintext (manifest.json.gz) and KMS-encrypted
				// (manifest.encrypted.json.gz) manifests, so `verify` works on
				// encrypted uploads instead of 404ing on the plaintext name (#474).
				termsafe.Printf("📥 Downloading manifest: s3://%s/%s/uploads/%s/\n", bucket, prefix, uploadID)
				// #1426: a manifest that records another upload ID is refused
				// unless --allow-relocated; it named the original's objects, so
				// --deep checked those.
				// #2132: verify writes nothing, so it reads an upload a release
				// before v0.44.0 stored for s3://b//p, under /p/.
				m, src, err := readUploadManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID,
					manifest.DownloadOptions{AllowRelocated: allowRelocated, RootedLocation: true})
				if err != nil {
					return manifestReadError(err) // #2392: once
				}

				termsafe.Printf("✅ Manifest downloaded successfully\n")
				// #1039: say which form was verified; a plaintext manifest is not authenticated.
				termsafe.Printf("   Manifest form: %s\n", src)
				termsafe.Print(relocatedNote(uploadID, src.RelocatedFrom))
				termsafe.Print(rootedNote(uploadID, src))

				// #554: an incremental upload is a chain of delta manifests linked
				// by PreviousManifestID, resolved here. #1615: the storage guard
				// judges the manifest read against the data it resolves to through
				// the chain, so it is resolved before the check below.
				chain := []*manifest.Manifest{m}
				srcs := map[string]manifest.ManifestSource{m.UploadID: src}
				if m.PreviousManifestID != "" {
					fetch := func(ctx context.Context, id string) (*manifest.Manifest, error) {
						pm, psrc, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, id,
							manifest.DownloadOptions{RootedLocation: true})
						if err == nil {
							srcs[id] = psrc
						}
						return pm, err
					}
					var cerr error
					if chain, cerr = manifest.ResolveChain(ctx, m, fetch); cerr != nil {
						return fmt.Errorf("failed to resolve incremental version chain: %w", cerr)
					}
				}
				// #1713: and a compacted chain of two roots, one version (#1713 review).
				eff := m
				if len(chain) > 1 {
					eff = manifest.MergeChain(chain)
				}
				// #2689 review, 2: before it reads a file it can't tell is the
				// dataset's, with why, and the permission that lets it tell.
				// #2689 review round 10, 1: only --deep reads one. Without it,
				// verify reads no data, as before the listing, and says what
				// the readers of the data refuse (below).
				rootErr := compactedRootErr(eff, prefix)
				if deep && rootErr != nil {
					return fmt.Errorf("verification failed: %w", rootErr)
				}
				termsafe.Print(mixedRootsOf(chain, eff).warning(termsafe.Stdout(), uploadID))
				// #2017 review round 2: as list says it, on stderr.
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), spelledCopiesNote(cmd.ErrOrStderr(), uploadID, manifest.CopiesUnderRootSpellings(eff)))
				readChain := manifest.NewReadChain(prefix, chain, srcs)
				var missing []string
				if !deep {
					// #1581: --deep checks this against every object it reads.
					storage := manifest.NewManifestStorageGuard(s3Client, bucket, prefix, uploadID).Chain(readChain).
						Trust(trustPlaintext).TrustKeys(trustKeys).AliasResolver(kmsClient)
					missing = warnManifestStorage(ctx, termsafe.Stdout(), bucket, storage)
				}
				termsafe.Println()

				// Validate manifest using the validation framework (Issue #91).
				//
				// #554: the single-manifest validator's shard/ID-range and
				// duplicate-chunk invariants hold only per-manifest, not on the merged
				// view, so validate EACH version individually and then verify the full
				// dataset (summary + --deep) against the merged effective manifest.
				var validationResult *manifest.ValidationResult
				if len(chain) > 1 {
					termsafe.Printf("🔗 Incremental version chain: %d versions\n", len(chain))
					termsafe.Printf("🔍 Validating each version...\n\n")
					for _, orig := range chain {
						v := manifest.NewValidator(orig)
						var res *manifest.ValidationResult
						if quick {
							res = v.ValidateQuick()
						} else {
							res = v.Validate()
						}
						if !res.Valid {
							termsafe.Printf("❌ Validation FAILED for version %s\n\n", orig.UploadID)
							printValidationFailure(res, verbose)
							return ErrSilent
						}
					}
					termsafe.Printf("✅ All %d versions structurally valid\n\n", len(chain))
					// Resolve the full current dataset for the summary + deep verify.
					m = manifest.MergeChain(chain)
					// #1046: dataset-completeness used to be hard-coded true. It is now
					// checked against the merged dataset.
					validationResult = validateChainDataset(chain, m)
				} else {
					termsafe.Printf("🔍 Validating manifest integrity...\n")
					validator := manifest.NewValidator(m)
					if quick {
						termsafe.Printf("   Mode: Quick validation (metadata only)\n\n")
						validationResult = validator.ValidateQuick()
					} else {
						termsafe.Printf("   Mode: Full validation (all checks)\n\n")
						validationResult = validator.Validate()
					}
				}

				// #2195: nor can a file other files of the dataset are under.
				manifest.CheckPathTypes(validationResult, m)

				// #2133: a data object a HEAD above found missing can't be
				// read, however consistent the manifest is.
				if validationResult.Valid && len(missing) > 0 {
					termsafe.Printf("❌ Validation: FAIL\n\n")
					termsafe.Printf("   The manifest is consistent, but S3 has no object at %d of the keys it names (above), so a restore of what is stored there fails.\n", len(missing))
					termsafe.Printf("   💡 Run with --deep to check every object the manifest names\n\n")
					return ErrSilent
				}

				// Display validation results
				if validationResult.Valid {
					termsafe.Printf("✅ Validation: PASS\n\n")

					// Display summary
					termsafe.Printf("📊 Dataset Summary:\n")
					termsafe.Printf("   Upload ID:        %s\n", m.UploadID)
					termsafe.Printf("   Total Files:      %s files\n", humanize.Comma(m.TotalFiles))
					termsafe.Printf("   Total Size:       %s\n", humanize.Bytes(uint64(m.TotalBytes)))
					direct := m.IsDirectUpload()
					if direct {
						// #1310: a direct upload has no shards or chunks to count;
						// its integrity rests on each file's own checksum.
						termsafe.Printf("   Storage:          %s\n", manifest.DirectStorageLabel)
						termsafe.Printf("   Checksums:        %s\n", directChecksumCoverage(m))
					} else {
						termsafe.Printf("   Total Shards:     %d\n", m.ShardCount)
						termsafe.Printf("   Total Chunks:     %d\n", m.TotalChunks)
						termsafe.Printf("   Checksums:        %s\n", chunkedChecksumCoverage(m)) // #1329
					}
					termsafe.Println()

					// Show warnings if any
					if validationResult.HasWarnings() {
						termsafe.Printf("⚠️  Warnings: %d\n", len(validationResult.Warnings))
						if verbose {
							termsafe.Println()
							for _, warning := range validationResult.Warnings {
								termsafe.Printf("   • %s\n", warning.Message)
							}
							termsafe.Println()
						} else {
							termsafe.Printf("   💡 Use --verbose to see detailed warnings\n\n")
						}
					}

					// Show validation checks passed
					if verbose {
						termsafe.Printf("✅ Checks Passed:\n")
						for check, passed := range validationResult.Checks {
							if passed {
								termsafe.Printf("   ✓ %s\n", check)
							}
						}
						termsafe.Println()
					}

					// Deep verification (#271): re-download stored objects and
					// recompute checksums to confirm the DATA matches the manifest,
					// not just that the manifest is internally consistent.
					if deep {
						// #1560: check each plaintext manifest against how its
						// version's data is stored, as the data is read; #1615:
						// each of the chain's, the one read above all.
						storage := manifest.NewManifestStorageGuard(s3Client, bucket, prefix, uploadID).Chain(readChain).
							Trust(trustPlaintext).TrustKeys(trustKeys).AliasResolver(kmsClient)
						derr := runDeepVerify(ctx, storage, storage, m, bucket, prefix, verbose)
						if errors.Is(derr, manifest.ErrManifestDowngrade) {
							return errors.Join(ErrSilent, derr)
						}
						// #1940: and the files a balance before v0.52.0 moved,
						// in each version's manifest as stored, whatever the
						// checks above found.
						misbalanced := checkRebalancedFiles(ctx, s3Client, chain, bucket, prefix, verbose)
						if derr != nil || misbalanced {
							// runDeepVerify prints its own per-file diagnostics, so
							// report failure by exit code alone. Returning instead of
							// calling os.Exit lets PersistentPostRun close the CPU
							// profile when --profile is set.
							return ErrSilent
						}
						return nil
					}

					// #2689 review round 6: the files a prune before v0.52.0
					// merged into the dataset from other uploads are bound to
					// it by their SHA-256 alone, which every reader checks, and
					// --deep checks now. Without it verify reads no data, as for
					// any upload: it says so, of the chain's merged view.
					termsafe.Print(mergedFilesNote(manifest.MergedFileCount(eff)))
					if rootErr != nil {
						termsafe.Printf("⚠️  Merged files: %v\n   verify --deep, restore, browse, download and shell refuse "+
							"these files until that listing runs; verify without --deep reads none of them\n\n", rootErr)
					}

					// "verified" would overstate this: nothing was downloaded or hashed
					// here. This path checks that the manifest is internally consistent
					// and describes the files it claims; it does not touch the stored
					// bytes. Saying "verified" here and then recommending --deep (which
					// until #713 failed on healthy data) was actively misleading.
					termsafe.Printf("✅ Manifest is consistent and describes %s files\n", humanize.Comma(m.TotalFiles))
					if len(m.Files) == 0 {
						// #1046: say so, rather than leave "0 files" to be noticed.
						termsafe.Printf("⚠️  Note: %s. There is nothing in it to restore.\n", emptyUploadReason)
						return nil
					}
					if direct {
						termsafe.Printf("   💡 Run with --deep to download each file's object and check it against its %s checksum\n", checksumName(m))
						return nil
					}
					termsafe.Printf("   💡 Run with --deep to download the stored data and check it against the manifest's checksums\n")
					return nil
				}

				// Validation failed
				termsafe.Printf("❌ Validation: FAIL\n\n")
				printValidationFailure(validationResult, verbose)
				// The failed checks are already printed; report failure through the
				// exit code without a duplicate error line.
				return ErrSilent
			}

			return eachTarget(slog.Default(), uploadTargetNames(targets), "uploads failed verification", func(i int) error {
				t := targets[i]
				if len(targets) > 1 {
					if i > 0 {
						termsafe.Println()
					}
					termsafe.Printf("━━━ Upload %d of %d: %s\n\n", i+1, len(targets), t.url)
				}
				return verifyOne(t.bucket, t.prefix, t.uploadID)
			})
		},
	}

	cmd.Flags().StringVarP(&bucket, "bucket", "b", "", "S3 bucket name (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "S3 prefix for upload (default: empty)")
	cmd.Flags().StringVarP(&uploadID, "upload-id", "u", "", "Upload ID to verify (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVar(&quick, "quick", false, "Quick validation (metadata only, fast)")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show detailed error and warning information")
	cmd.Flags().BoolVar(&deep, "deep", false, "Deep verification: re-download stored objects and recompute checksums against the manifest (data-level integrity)")
	// #2213: --deep downloaded everything while --quick weakened its
	// structural check, and both were accepted.
	markExclusive(cmd, "quick", "deep") // #3026: --quick=false is no use of it
	addAllowRelocatedFlag(cmd, &allowRelocated)
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext)
	addTrustManifestKeyFlag(cmd, &trustKeys)

	return cmd
}

// printValidationFailure prints a validator's errors, warnings, and failed
// checks (with per-field detail under --verbose). Shared by the single-manifest
// and per-version (incremental chain, #554) validation paths.
func printValidationFailure(result *manifest.ValidationResult, verbose bool) {
	termsafe.Printf("❌ Errors: %d\n\n", len(result.Errors))
	for _, err := range result.Errors {
		termsafe.Printf("   • %s\n", err.Message)
		if verbose {
			termsafe.Printf("     Field:    %s\n", err.Field)
			termsafe.Printf("     Expected: %s\n", err.Expected)
			termsafe.Printf("     Actual:   %s\n", err.Actual)
			termsafe.Println()
		}
	}

	if result.HasWarnings() {
		termsafe.Printf("\n⚠️  Warnings: %d\n\n", len(result.Warnings))
		for _, warning := range result.Warnings {
			termsafe.Printf("   • %s\n", warning.Message)
			if verbose {
				termsafe.Printf("     Field:    %s\n", warning.Field)
				termsafe.Printf("     Expected: %s\n", warning.Expected)
				termsafe.Printf("     Actual:   %s\n", warning.Actual)
				termsafe.Println()
			}
		}
	}

	termsafe.Printf("\n❌ Failed Checks:\n")
	for check, passed := range result.Checks {
		if !passed {
			termsafe.Printf("   ✗ %s\n", check)
		}
	}
	termsafe.Println()
}

// deepVerifyPassed is the overall verdict: both phases must be clean, except
// that the chunk phase is SKIPPED when the manifest records no chunks (#724).
//
// Extracted so the policy is testable. Inline, it was `chunksPassed &&
// filesPassed`, and because DeepVerifyResult.Passed() requires TotalChunks > 0 to
// avoid a vacuous pass, a direct-upload dataset — which legitimately has no
// chunks — could never pass no matter how cleanly its files verified.
//
// The vacuous-pass concern still holds on the file side: FilesVerifyResult.Passed()
// requires TotalFiles > 0, so a manifest describing nothing cannot pass here either.
func deepVerifyPassed(chunks *manifest.DeepVerifyResult, files *manifest.FilesVerifyResult) bool {
	if !files.Passed() {
		return false
	}
	return chunks.NotApplicable() || chunks.Passed()
}

// runDeepVerify re-downloads each chunk object, recomputes its checksum, and
// compares it to the manifest. It prints a per-chunk report and returns an
// error if any chunk is corrupted, missing, or unverifiable (#271).
// bucket and prefix are where the manifest was actually read from; chunk objects
// are fetched there rather than from the location recorded inside the manifest.
// A deep verify that silently read the ORIGINAL would report a copied archive as
// intact without touching a byte of it (#335 for the bucket, #1032 for the
// prefix).
//
// storage, when not nil, is what s3Client found about the manifests of the
// data it read (#1560): a refusal fails the check, with an error that is
// manifest.ErrManifestDowngrade, after the data has been checked.
func runDeepVerify(ctx context.Context, s3Client manifest.S3Downloader, storage manifestStorageVerdict, m *manifest.Manifest,
	bucket, prefix string, verbose bool) error {
	termsafe.Printf("🔬 Deep verification: re-downloading and checksumming stored data...\n")
	// #1046: an empty upload failed here with no reason given. It still fails:
	// a data check that read nothing can't pass, or a manifest stripped of its
	// files would pass too. But it says why.
	if len(m.Files) == 0 {
		termsafe.Printf("❌ Deep verification FAIL — %s, so there is no stored data to check\n", emptyUploadReason)
		return fmt.Errorf("deep verification failed: %s", emptyUploadReason)
	}
	if m.ChecksumAlgorithm == "" {
		termsafe.Printf("⚠️  This manifest predates checksum capture (no algorithm recorded).\n")
		termsafe.Printf("    Deep verify cannot confirm data integrity for it.\n\n")
	} else {
		termsafe.Printf("   Algorithm: %s | Chunks: %d\n\n", m.ChecksumAlgorithm, len(m.Chunks))
	}

	verifier := manifest.NewDeepVerifier(m, s3Client).SetBucket(bucket).SetPrefix(prefix)
	result, err := verifier.VerifyChunks(ctx)
	if err != nil {
		termsafe.Printf("❌ Deep verification aborted: %v\n", err)
		return err
	}

	// #3008: each key and path on its row.
	w := termsafe.Stdout()
	if verbose || !result.Passed() || result.StructureOnly > 0 {
		for _, c := range result.Chunks {
			switch c.Status {
			case manifest.ChunkVerifyOK:
				if verbose {
					termsafe.Printf("   ✓ chunk %d (%s)\n", c.ChunkID, termsafe.LineFor(w, c.S3Key))
				}
			case manifest.ChunkVerifyStructureOnly:
				// #1334: this used to print "✓": only the frame structure was
				// checked, against no checksum.
				termsafe.Printf("   ⚠ chunk %d STRUCTURE ONLY: %s (%s)\n", c.ChunkID, termsafe.LineFor(w, c.Detail), termsafe.LineFor(w, c.S3Key))
			case manifest.ChunkVerifyMismatch:
				termsafe.Printf("   ✗ chunk %d CORRUPTED: expected %s, got %s\n", c.ChunkID, c.Expected, c.Actual)
			case manifest.ChunkVerifyMissing:
				termsafe.Printf("   ✗ chunk %d MISSING: %s (%s)\n", c.ChunkID, termsafe.LineFor(w, c.S3Key), termsafe.LineFor(w, c.Err))
			case manifest.ChunkVerifyUnverifiable:
				termsafe.Printf("   ⚠ chunk %d UNVERIFIABLE: no checksum recorded\n", c.ChunkID)
			case manifest.ChunkVerifyArchived:
				termsafe.Printf("   ⏸ chunk %d ARCHIVED: %s\n", c.ChunkID, termsafe.LineFor(w, c.Err))
			}
		}
		termsafe.Println()
	}

	termsafe.Printf("📊 Deep Verify: %d OK, %d corrupted, %d missing, %d unverifiable%s%s (of %d chunks)\n",
		result.OK, result.Mismatched, result.Missing, result.Unverifiable, archivedCount(result.Archived),
		structureOnlyCount(result.StructureOnly), result.TotalChunks)

	// #724: a direct-upload dataset records no chunks, so there is nothing to verify
	// at the chunk level. That is "not applicable", not a failure — reporting FAIL
	// here condemned datasets whose files all verified.
	switch {
	case result.NotApplicable():
		termsafe.Printf("⊘ Chunk objects: not applicable — this dataset stores one object per file (direct upload), so integrity is established per file below\n")
	case result.Passed() && result.StructureOnly > 0:
		// #1334: not a failure, as before, but not a match either.
		termsafe.Printf("⚠️  Chunk objects: %d of %d match the manifest; %d had only their frame structure checked, with no checksum to compare, so their files are proven only by their own checksums (below)\n",
			result.OK, result.TotalChunks, result.StructureOnly)
	case result.Passed():
		termsafe.Printf("✅ Chunk objects PASS — all %d chunk objects match the manifest\n", result.TotalChunks)
	default:
		termsafe.Printf("❌ Chunk verification FAIL\n")
	}

	// File-level verification: extract each file and confirm its content hash.
	// Proves end-to-end source->restore identity, not just object integrity.
	termsafe.Printf("\n🔬 Verifying per-file content checksums...\n")
	fileRes, ferr := verifier.VerifyFiles(ctx)
	if ferr != nil {
		termsafe.Printf("❌ File verification aborted: %v\n", ferr)
		return ferr
	}

	if verbose || !fileRes.Passed() {
		for _, f := range fileRes.Files {
			switch f.Status {
			case manifest.ChunkVerifyMismatch:
				if f.Detail != "" {
					termsafe.Printf("   ✗ %s CORRUPTED: %s\n", termsafe.LineFor(w, f.Path), termsafe.LineFor(w, f.Detail))
				} else {
					termsafe.Printf("   ✗ %s CORRUPTED: expected %s, got %s\n", termsafe.LineFor(w, f.Path), f.Expected, f.Actual)
				}
			case manifest.ChunkVerifyMissing:
				// #724: say WHICH kind of absence. "MISSING from its chunk" was printed
				// for direct-mode files that were present all along, because verify
				// resolved them only through chunks.
				if f.Detail != "" {
					termsafe.Printf("   ✗ %s MISSING: %s\n", termsafe.LineFor(w, f.Path), termsafe.LineFor(w, f.Detail))
				} else {
					termsafe.Printf("   ✗ %s MISSING from its chunk\n", termsafe.LineFor(w, f.Path))
				}
			case manifest.ChunkVerifyUnverifiable:
				if f.Detail != "" {
					termsafe.Printf("   ⚠ %s UNVERIFIABLE: %s\n", termsafe.LineFor(w, f.Path), termsafe.LineFor(w, f.Detail))
				} else {
					termsafe.Printf("   ⚠ %s UNVERIFIABLE: no per-file checksum, and its chunk's bytes could not be proven either\n", termsafe.LineFor(w, f.Path))
				}
			case manifest.ChunkVerifyArchived:
				termsafe.Printf("   ⏸ %s ARCHIVED: %s\n", termsafe.LineFor(w, f.Path), termsafe.LineFor(w, f.Detail))
			case manifest.ChunkVerifyCoveredByChunk:
				if verbose {
					termsafe.Printf("   ✓ %s (via chunk %d digest)\n", termsafe.LineFor(w, f.Path), f.ChunkID)
				}
			case manifest.ChunkVerifyOK:
				if verbose {
					termsafe.Printf("   ✓ %s\n", termsafe.LineFor(w, f.Path))
				}
			}
		}
		termsafe.Println()
	}

	termsafe.Printf("📊 File Verify: %d OK, %d covered by chunk digest, %d corrupted, %d missing, %d unverifiable%s (of %d files)\n",
		fileRes.OK, fileRes.CoveredByChunk, fileRes.Mismatched, fileRes.Missing,
		fileRes.Unverifiable, archivedCount(fileRes.Archived), fileRes.TotalFiles)

	if err := reportManifestStorage(storage); err != nil {
		return err
	}

	if deepVerifyPassed(result, fileRes) {
		// Be explicit about the granularity actually proven. Uploads since #548
		// record no per-file checksum on framed chunks, so most datasets are proven
		// per chunk — a full proof of the stored bytes, but a corrupt chunk
		// implicates all of its files rather than naming one. Saying "files match
		// the manifest" without that distinction would overstate it (#713).
		if result.NotApplicable() {
			// No chunks exist, so saying "N chunks ... match" would be nonsense.
			termsafe.Printf("✅ Deep verification PASS — %d files match the manifest, each verified by its own checksum against its own stored object\n",
				fileRes.TotalFiles)
		} else if fileRes.FullyVerifiedPerFile() {
			// result.OK is every chunk unless some had only their structure
			// checked (#1334).
			termsafe.Printf("✅ Deep verification PASS — %d chunks and %d files match the manifest, every file by its own checksum%s\n",
				result.OK, fileRes.TotalFiles, structureOnlyNote(result.StructureOnly))
		} else {
			termsafe.Printf("✅ Deep verification PASS — %d chunks and %d files match the manifest (%d proven by their chunk's digest: the bytes are confirmed, but corruption localises to a chunk rather than a single file)%s\n",
				result.OK, fileRes.TotalFiles, fileRes.CoveredByChunk, structureOnlyNote(result.StructureOnly))
		}
		return nil
	}

	termsafe.Printf("❌ Deep verification FAIL\n")
	if result.Archived > 0 || fileRes.Archived > 0 {
		// #1046: these objects are present, so this is not data loss, but nothing
		// in them was read.
		termsafe.Printf("   ⏸ Archived objects (GLACIER, DEEP_ARCHIVE, or an INTELLIGENT_TIERING archive tier) can't be read until they are restored.\n")
		termsafe.Printf("     cargoship restore requests the retrieval; run verify --deep again once it completes.\n")
	}
	return fmt.Errorf("deep verification failed: chunks(%d corrupted, %d missing, %d unverifiable, %d archived) files(%d corrupted, %d missing, %d unverifiable, %d archived)",
		result.Mismatched, result.Missing, result.Unverifiable, result.Archived,
		fileRes.Mismatched, fileRes.Missing, fileRes.Unverifiable, fileRes.Archived)
}

// addTrustPlaintextManifestFlag adds --trust-plaintext-manifest, for a command
// that reads an upload's data (#1560).
func addTrustPlaintextManifestFlag(cmd *cobra.Command, v *bool) {
	cmd.Flags().BoolVar(v, "trust-plaintext-manifest", false,
		"Accept a plaintext manifest that isn't stored under the KMS key of its upload's data "+
			"(written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest")
}

// addTrustManifestKeyFlag adds --trust-manifest-key, for a command that
// reads an upload's data or its chain's manifests (#2300).
func addTrustManifestKeyFlag(cmd *cobra.Command, v *manifestKeys) {
	cmd.Flags().Var(v, "trust-manifest-key",
		"Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a "+
			"comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the "+
			"version it builds on, or its data, is not trusted")
}

// manifestKeys is --trust-manifest-key's value: the KMS keys, each named by
// its key ARN or key ID, whose sealed manifests are trusted (#2300). An alias
// is refused: it names whichever key it points at now. A value may list keys
// separated by commas, as pflag's string slices take them (#2300 review): no
// key ARN or ID holds one.
type manifestKeys []string

// String joins the keys.
func (k *manifestKeys) String() string { return strings.Join(*k, ",") }

// Type names the value in help.
func (k *manifestKeys) Type() string { return "key-arn" }

// Set adds the keys s lists, separated by commas; none when any of them
// doesn't name one key.
func (k *manifestKeys) Set(s string) error {
	keys := strings.Split(s, ",")
	for i, key := range keys {
		keys[i] = strings.TrimSpace(key)
		if !encryption.NamesOneKey(keys[i]) {
			return fmt.Errorf("%q doesn't name one KMS key: give its key ARN (an alias names whichever key it points at "+
				"now; 'aws kms describe-key --key-id ALIAS' shows the ARN of the one it does)", keys[i])
		}
	}
	*k = append(*k, keys...)
	return nil
}

// manifestStorageVerdict is what a manifest.ManifestStorageGuard found (#1560).
type manifestStorageVerdict interface {
	Err() error
	Notes() []string
}

// trustPlaintextHint names the opt-out in a refusal of an unauthenticated
// manifest (#1560).
const trustPlaintextHint = "if you know the manifest is genuine (" + plaintextGenuineWhy + "), pass " +
	"--trust-plaintext-manifest"

// plaintextGenuineWhy is how a genuine plaintext manifest comes to be
// refused, for the hints that name --trust-plaintext-manifest. The last:
// a dataset synced without --kms-key-id stores its manifests under the
// bucket's default encryption, and once that changes, a sync that only
// deleted files stores a version that names no data, and records no key,
// under the new default, not under the key of the data it is judged by
// (#2194), a compacted version's pruned objects among them (#2507 review
// round 2, M2).
const plaintextGenuineWhy = "written by a CargoShip older than v0.44.0, rewritten by hand, or written by a sync " +
	"without --kms-key-id that only deleted files, run after the bucket's default encryption changed"

// trustKeyHint names the opt-out in a refusal of an encrypted manifest sealed
// under a key that isn't shown to be its dataset's (#2300). A change of key
// takes both keys (#2415). It ends with the flag, as jobTrustHint names the
// command to pass it to after it (#2454 review, N2).
const trustKeyHint = "a change of key is trusted only with both keys: if each key the refusal names is one of this " +
	"dataset's (a sync with a new --kms-key-id), pass --trust-manifest-key with each key's ARN"

// aliasKeyHint is trustKeyHint for refusals that are each of a version below
// a plaintext one written before v0.44.0 that records an alias (#2421 review
// 5): one key, which the refusal says how to check, and no change of key,
// which trustKeyHint would say it is, and the refusal says (review 6, nit
// 3). It ends with the flag, as trustKeyHint does.
const aliasKeyHint = "the refusal names one key, and says how to tell whether it is a key the alias named while this " +
	"dataset was written: if it is, pass --trust-manifest-key with that key's ARN"

// keyTrustHint is trustKeyHint for err, a guard's key refusals:
// aliasKeyHint when each of them is a recorded alias's (aliasRefusalsOnly).
func keyTrustHint(err error) string {
	if aliasRefusalsOnly(err) {
		return aliasKeyHint
	}
	return trustKeyHint
}

// aliasRefusalsOnly reports whether err holds a *manifest.ManifestKeyError
// with Alias set, and no other refusal of a key: no ManifestKeyError
// without it, nor ErrManifestKeyNotTrusted but through one.
func aliasRefusalsOnly(err error) bool {
	alias, other := false, false
	var walk func(error)
	walk = func(e error) {
		if e == nil || other {
			return
		}
		if ke, ok := e.(*manifest.ManifestKeyError); ok {
			alias, other = alias || ke.Alias != "", other || ke.Alias == ""
			return
		}
		if e == manifest.ErrManifestKeyNotTrusted {
			other = true
			return
		}
		switch u := e.(type) {
		case interface{ Unwrap() []error }:
			for _, x := range u.Unwrap() {
				walk(x)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	walk(err)
	return alias && !other
}

// retryCheckHint is the way past a read's check that couldn't run, for a
// failure S3 or the network may not repeat (manifest.ManifestUncheckedError,
// #2404 review round 4, nit a): a 5xx or a throttle the SDK's retries didn't
// outlast. A trust flag got past it, as the refusal it was, which advised
// trusting a key for a failure a retry clears.
const retryCheckHint = "where a check couldn't run for a failure S3 or the network may not repeat, run the command again"

// lostDataHint is the hint for checks that couldn't run which running the
// command again doesn't get past, in place of retryCheckHint (#2573 review,
// N2): a version below a sealed one whose data wasn't seen (#2569), was
// stored over (#2541), or is stored outside KMS under a manifest that records
// a key (#2582 review round 2, B2). n2: the key to store it under is the one
// the version's manifest records, which a read judges it by (#2575). Objects missing, a HEAD S3 refuses and data stored over
// stay so; the refusal names the ways out, and this hint names them too.
const lostDataHint = "neither a trust flag nor running the command again gets past this: " + lostWays + ", as it says"

// deniedDataHint is lostDataHint's way first, for data whose HEADs S3
// refused (manifest.ManifestUncheckedError.Denied, #2573 review round 2,
// N5): objects that are there, which the reader may not read. The HEAD takes
// s3:GetObject, and the read that follows kms:Decrypt (round 3, n3).
const deniedDataHint = "if S3 refused the HEADs of objects that are there, give the reader s3:GetObject on them, and " +
	"kms:Decrypt on their key to read them, and run the command again; otherwise "

// lostWays are the ways past a check no flag or retry gets past. A version
// whose manifest records no key stores its manifests again too (#2585 review
// round 2): data stored again alone below one outside KMS is stored over
// (#2562).
const lostWays = "store the data it names again, under the KMS key its manifest records (when it records none, under " +
	"the dataset's, and its manifests too unless they are stored under it already), or write a full version " +
	"(sync --force)"

// lostDataSuffix follows the flags a refusal names, or retryCheckHint, when
// it has a check beside it that no flag or retry gets past (#2573 review
// round 2, N6): the flags alone don't get the read through.
// deniedDataSuffix is lostDataSuffix for one whose HEADs S3 refused, with
// the permission way first, as uncheckedHint gives it (round 3, n1).
const (
	lostDataSuffix   = "the rest is unchecked whatever is trusted: " + lostWays
	deniedDataSuffix = "the rest is unchecked whatever is trusted: " + deniedDataHint + lostWays
)

// lostSuffix is "; " and lostDataSuffix, or deniedDataSuffix, when err holds
// a check no flag or retry gets past (lost); "" otherwise.
func lostSuffix(err error) string {
	switch {
	case lost(err, true):
		return "; " + deniedDataSuffix
	case lost(err, false):
		return "; " + lostDataSuffix
	}
	return ""
}

// manifestTrustHint names the opt-out for err, a guard's refusals
// (#1560, #2300): trustPlaintextHint for a plaintext manifest's,
// keyTrustHint's for an encrypted one's, both for both. A check that couldn't
// run, for a failure S3 or the network may not repeat, is run again
// (retryCheckHint): alone, it names no trust flag.
func manifestTrustHint(err error) string {
	return trustHintTo(err, "")
}

// trustHintTo is manifestTrustHint with to after each flag it names, such as
// " to `cargoship restore`", so a refusal of both kinds names the command for
// both flags (#2454 review, R2).
func trustHintTo(err error, to string) string {
	if uncheckedOnly(err) {
		return uncheckedHint(err)
	}
	return flagHintTo(err, to) + retrySuffix(err)
}

// uncheckedHint is the hint for err, checks that couldn't run and no
// refusal: retryCheckHint when running the command again may get past one of
// them, a ManifestUncheckedError that is retryable or a HEAD that failed,
// which plain verify's CheckHead joins flat beside them; lostDataHint when it
// gets past none (#2573 review, N2). Round 3, n2: with one it gets past
// beside one it doesn't, retryCheckHint and lostSuffix, as retrySuffix gives
// them after a refusal's flags. PR #2582 review round 4, R3-N1: an alias
// kms:DescribeKey failed to resolve for a reason a retry gets again is
// neither, aliasFixHint, beside retryCheckHint when there is one it may get
// past, and before lostSuffix.
func uncheckedHint(err error) string {
	parts := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		if _, one := err.(*manifest.ManifestUncheckedError); !one {
			parts = j.Unwrap()
		}
	}
	for _, p := range parts {
		var unchecked *manifest.ManifestUncheckedError
		if retryable(p) || !errors.As(p, &unchecked) && !errors.Is(p, manifest.ErrManifestDowngrade) &&
			!aliasFailureRepeats(p) {
			return retryCheckHint + aliasSuffix(err) + lostSuffix(err)
		}
	}
	if aliasFailureRepeats(err) {
		return aliasFixHint + lostSuffix(err)
	}
	if lost(err, true) {
		return deniedDataHint + lostDataHint
	}
	return lostDataHint
}

// lost reports whether err, a guard's, holds a check that couldn't run that
// no flag or retry gets past (retryable's exception), with denied one whose
// HEADs S3 refused (#2573 review round 2, N5 and N6). PR #2582 review round
// 4, R3-N1: an alias kms:DescribeKey failed to resolve for a reason a retry
// gets again isn't one: it is no data lost, and its way out is aliasFixHint.
func lost(err error, denied bool) bool {
	switch e := err.(type) {
	case *manifest.ManifestUncheckedError:
		return !retryable(e) && !aliasFailureRepeats(e.Err) && (!denied || e.Denied)
	case interface{ Unwrap() []error }:
		for _, p := range e.Unwrap() {
			if lost(p, denied) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return lost(e.Unwrap(), denied)
	}
	return false
}

// retryable reports whether err, a guard's, holds a check that couldn't run
// (manifest.ManifestUncheckedError) that running the command again may get
// past: any but one that leaves a version unchecked for data below it that
// wasn't seen (#2569) or was stored over (#2541), or stored outside KMS
// under a manifest that records a key (#2582 review round 2, B2), which stay
// so (#2573 review, N2), and one for an alias kms:DescribeKey failed to
// resolve for a reason a retry gets again (round 4, R3-N1), until what it
// names is fixed (aliasFixHint).
func retryable(err error) bool {
	switch e := err.(type) {
	case *manifest.ManifestUncheckedError:
		return e.Below == "" || !e.Unseen && !errors.Is(e.Err, manifest.ErrDataStoredOver) &&
			!errors.Is(e.Err, manifest.ErrDataOutsideRecordedKey) && !aliasFailureRepeats(e.Err)
	case interface{ Unwrap() []error }:
		for _, p := range e.Unwrap() {
			if retryable(p) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return retryable(e.Unwrap())
	}
	return false
}

// flagHintTo is trustHintTo's flags alone, for err's refusals.
func flagHintTo(err error, to string) string {
	var plain *manifest.UnauthenticatedManifestError
	switch key := errors.Is(err, manifest.ErrManifestKeyNotTrusted); {
	case key && errors.As(err, &plain):
		return trustPlaintextHint + to + "; " + keyTrustHint(err) + to
	case key:
		return keyTrustHint(err) + to
	}
	return trustPlaintextHint + to
}

// uncheckedOnly reports whether err, a guard's, holds checks that couldn't
// run (manifest.ManifestUncheckedError) and no refusal: its hint names no
// trust flag, only retryCheckHint.
func uncheckedOnly(err error) bool {
	var unchecked *manifest.ManifestUncheckedError
	return errors.As(err, &unchecked) && !errors.Is(err, manifest.ErrManifestDowngrade)
}

// retrySuffix is "; " and retryCheckHint when err holds a check that
// couldn't run, to follow the flags its refusals name; "" otherwise, and
// when running the command again gets past none of them (retryable, #2573
// review, N2), whose own message names the ways out. #2573 review round 2,
// N6: and lostSuffix when one is a check no flag or retry gets past, which
// the flags alone don't get the read through. PR #2582 review round 4,
// R3-N1: and aliasSuffix before it.
func retrySuffix(err error) string {
	var suffix string
	var unchecked *manifest.ManifestUncheckedError
	if errors.As(err, &unchecked) && retryable(err) {
		suffix = "; " + retryCheckHint
	}
	return suffix + aliasSuffix(err) + lostSuffix(err)
}

// aliasFixHint is the way past a check that couldn't run because
// kms:DescribeKey failed to resolve an alias a version's manifest records,
// for a reason running the command again gets again (#2582 review round 4,
// R3-N1: an expired token, a TLS failure, an invalid ARN, a cancelled
// request), in place of retryCheckHint. It is no data lost either
// (lostDataHint). PR #2585 review round 2, R4-n1: the fault may be the alias
// itself, which only a full version gets past.
const aliasFixHint = "where kms:DescribeKey couldn't resolve an alias for a failure that repeats, fix what it names " +
	"(the credentials, the KMS endpoint or region, or the alias) and run the command again, or, if no one can " +
	"resolve the alias, write a full version (sync --force)"

// aliasSuffix is "; " and aliasFixHint when err holds such a check, to
// follow retryCheckHint or the flags a refusal names; "" otherwise.
func aliasSuffix(err error) string {
	if aliasFailureRepeats(err) {
		return "; " + aliasFixHint
	}
	return ""
}

// aliasFailureRepeats reports whether err holds a
// manifest.AliasUnresolvedError whose failure a retry gets again. PR #2585
// review round 2, R2-n3: a cancelled request isn't one, though it isn't
// Passing either, so it gets retryCheckHint, as the guard's text says.
func aliasFailureRepeats(err error) bool {
	var a *manifest.AliasUnresolvedError
	return errors.As(err, &a) && !a.Passing && !errors.Is(a.Err, context.Canceled)
}

// reportManifestStorage prints what storage found about the upload's
// manifests and returns its refusal, wrapped with the opt-out (#1560). A nil
// storage found nothing.
func reportManifestStorage(storage manifestStorageVerdict) error {
	if storage == nil {
		return nil
	}
	for _, n := range storage.Notes() {
		termsafe.Printf("\n⚠️  %s\n", n)
	}
	err := storage.Err()
	if err == nil {
		return nil
	}
	what := "is not trusted"
	if !errors.Is(err, manifest.ErrManifestDowngrade) {
		what = "couldn't be checked" // manifest.ManifestUncheckedError alone
	}
	termsafe.Printf("\n❌ Deep verification FAIL — the manifest %s:\n   %v\n   💡 %s\n", what, err, manifestTrustHint(err))
	return fmt.Errorf("deep verification failed: %w; %s", err, manifestTrustHint(err))
}

// compactedRootErr returns the first manifest.ObjectKeys.CompactedRootErr of
// m's files, read from prefix: why the read of a version a prune before
// v0.52.0 compacted couldn't tell whether its root's files, where a direct
// upload before #2052 stored them, are the dataset's (#2689 review, 2).
func compactedRootErr(m *manifest.Manifest, prefix string) error {
	keys := manifest.NewObjectKeys(m, prefix)
	for _, f := range m.Files {
		if err := keys.CompactedRootErr(keys.Key(f.S3Key)); err != nil {
			return err
		}
	}
	return nil
}

// mergedFilesNote is what verify without --deep says of the n files a prune
// before v0.52.0 merged into the dataset from older uploads
// (manifest.MergedFileCount): "" for none. It reads none of them (#2689
// review round 6).
func mergedFilesNote(n int) string {
	switch n {
	case 0:
		return ""
	case 1:
		return "ℹ️  Merged files: 1 file a prune before v0.52.0 merged into this dataset from an older upload is " +
			"checked against its recorded SHA-256 when it is read, and verify --deep checks it now\n\n"
	}
	return fmt.Sprintf("ℹ️  Merged files: %d files a prune before v0.52.0 merged into this dataset from older uploads "+
		"are checked against their recorded SHA-256 when they are read, and verify --deep checks them now\n\n", n)
}

// readRefusal prints to w what storage noted while verb read an upload's data,
// and returns its refusal with the opt-out, nil when it refused nothing
// (#1560, #1581). restored files, whose reads it didn't refuse, were
// written to dir.
func readRefusal(w io.Writer, storage manifestStorageVerdict, verb string, restored int64, dir string) error {
	for _, n := range storage.Notes() {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", n)
	}
	err := storage.Err()
	if err == nil {
		return nil
	}
	written := ""
	if restored > 0 {
		written = fmt.Sprintf(" (%d file(s) whose reads weren't refused were written to %s)", restored, dir)
	}
	return fmt.Errorf("%s refused: %w%s; %s", verb, err, written, manifestTrustHint(err))
}

// warnManifestStorage is what verify says about how the manifest it read is
// stored, without --deep (#1581). It reads no data, so it refuses nothing, but
// HEADs of data objects show whether --deep would refuse the manifest: up to
// three of each version's own, from the version read down its chain (#1615),
// until one is under a KMS key. Only then does a further HEAD read how a
// plaintext manifest object is stored; an encrypted one takes none (see
// CheckHead). It names each data object in bucket its HEADs found missing,
// and returns their keys (#2133): a read of one fails, so verify does. A HEAD
// S3 refused is "not checked", as before.
func warnManifestStorage(ctx context.Context, w io.Writer, bucket string, storage *manifest.ManifestStorageGuard) []string {
	err := storage.CheckHead(ctx)
	for _, n := range storage.Notes() {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", n)
	}
	missing := storage.Missing()
	for _, k := range missing {
		_, _ = fmt.Fprintf(w, "❌ Data object missing: s3://%s/%s: S3 has no object there, nor at any other key a read looks for it at\n",
			bucket, termsafe.LineFor(w, k)) // #3008
	}
	printStorageCheck(w, err)
	return missing
}

// printStorageCheck prints to w what plain verify says of err, CheckHead's
// verdict on how the manifest it read is stored, after the notes and the
// objects missing (warnManifestStorage): nothing for nil.
func printStorageCheck(w io.Writer, err error) {
	switch refusal, unchecked := storageRefusal(err); {
	case refusal != nil:
		_, _ = fmt.Fprintf(w, "⚠️  The manifest is not trusted: %v\n"+
			"   verify --deep refuses this manifest, and restore, download, browse and shell read no data through it.\n"+
			"   💡 %s\n", refusal, manifestTrustHint(refusal))
		if unchecked != nil {
			_, _ = fmt.Fprintf(w, "   Manifest storage: not fully checked: %s\n   💡 %s\n", indentLines(unchecked),
				uncheckedHint(unchecked))
		}
	case errors.Is(err, manifest.ErrDataObjectMissing):
		// #2140 review: an older version's HEAD may have been refused, so
		// only the first object looked for is known to be missing.
		_, _ = fmt.Fprintf(w, "   Manifest storage: not checked: no data object it looked for was found (%v)\n", err)
	case manifest.IsAccessDenied(err):
		// A retry doesn't get past S3's refusal of the HEAD.
		_, _ = fmt.Fprintf(w, "   Manifest storage: not checked: %v\n", err)
	case err != nil:
		// #2527 review, F4: the way past it, as with a refusal; #2573
		// review, N2: not a retry, for data below a sealed version that
		// wasn't seen or was stored over.
		_, _ = fmt.Fprintf(w, "   Manifest storage: not checked: %s\n   💡 %s\n", indentLines(err), uncheckedHint(err))
	}
}

// indentLines is err's message with each line after the first indented as
// warnManifestStorage's lines are, so each failed HEAD of a join is on a line
// of its own within the block, not at column 0 (#2527 review round 2).
func indentLines(err error) string {
	return strings.ReplaceAll(err.Error(), "\n", "\n   ")
}

// storageRefusal splits err, CheckHead's, into the refusals it holds and the
// rest (#2505): CheckHead joins a HEAD that failed to a refusal of the HEAD's
// key (#2491 review), and verify printed that HEAD's error inside the
// refusal, as a line of it, and nothing said the check was incomplete.
// refusal is nil when err holds none.
func storageRefusal(err error) (refusal, rest error) {
	if !errors.Is(err, manifest.ErrManifestDowngrade) {
		return nil, err
	}
	parts := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		parts = j.Unwrap()
	}
	var refused, other []error
	for _, p := range parts {
		if errors.Is(p, manifest.ErrManifestDowngrade) {
			refused = append(refused, p)
		} else {
			other = append(other, p)
		}
	}
	return errors.Join(refused...), errors.Join(other...)
}

// keysRefusal prints to w the notes of judging the KMS keys the encrypted
// manifests a command read are sealed under, and returns err, the refusals,
// with the opt-out; nil when there are none (#2300). It is for a command that
// reads an upload's manifests but none of its data, so it judges only what
// reads none (manifest.CheckManifestKeys), as the dvc commands do. The
// opt-out is named only for a key refused: no key trusted clears a HEAD that
// failed (manifest.ErrManifestUnchecked, #2421 review 3).
func keysRefusal(w io.Writer, verb string, notes []string, err error) error {
	for _, n := range notes {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", n)
	}
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, manifest.ErrManifestKeyNotTrusted):
		return fmt.Errorf("%s refused: %w", verb, err)
	}
	return fmt.Errorf("%s refused: %w; %s", verb, err, keyTrustHint(err))
}

// warnManifestKeys is keysRefusal for a command that only shows the manifests
// it read, as list, info and the dataset commands do: it prints the refusals
// on w, and the command goes on (#2300).
func warnManifestKeys(w io.Writer, notes []string, err error) {
	for _, n := range notes {
		_, _ = fmt.Fprintf(w, "⚠️  %s\n", n)
	}
	switch {
	case err == nil:
		return
	case !errors.Is(err, manifest.ErrManifestKeyNotTrusted):
		_, _ = fmt.Fprintf(w, "⚠️  WARNING: a manifest shown couldn't be checked: %v\n", err) // #2421 review 3
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️  WARNING: a manifest shown is not trusted: %v\n"+
		"   restore, download, browse, shell, dvc and verify --deep refuse it.\n   💡 %s\n", err, keyTrustHint(err))
}

// checksumName names m's checksum algorithm for output: "sha256", or
// "recorded" for a manifest that predates the field.
func checksumName(m *manifest.Manifest) string {
	if m.ChecksumAlgorithm == "" {
		return "recorded"
	}
	return m.ChecksumAlgorithm
}

// directChecksumCoverage says how many of a direct upload's files carry their
// own checksum, which is what verify --deep checks each object against (#1310).
func directChecksumCoverage(m *manifest.Manifest) string {
	c := m.ChecksumCoverage()
	if c.FilesWithChecksum == 0 {
		return "none recorded, so verify --deep can't check the files"
	}
	return fmt.Sprintf("%s for %s of %s files", checksumName(m), comma(c.FilesWithChecksum), comma(c.Files))
}

// chunkedChecksumCoverage says what checksums a chunked upload records, which
// verify --deep checks its chunks and files against (#1329). A framed chunk
// records a checksum per frame, not one for the whole object.
func chunkedChecksumCoverage(m *manifest.Manifest) string {
	c := m.ChecksumCoverage()
	if c.ChunksWithChecksum() == 0 && c.FilesWithChecksum == 0 {
		return "none recorded, so verify --deep can't check the data"
	}
	var how string
	switch {
	case c.ChunksWhole > 0 && c.ChunksFramed > 0:
		how = fmt.Sprintf(" (%s whole-object, %s per frame)", comma(c.ChunksWhole), comma(c.ChunksFramed))
	case c.ChunksWhole > 0:
		how = " (whole-object)"
	case c.ChunksFramed > 0:
		how = " (per frame)"
	}
	return fmt.Sprintf("%s for %s of %s chunks%s, %s of %s files", checksumName(m),
		comma(c.ChunksWithChecksum()), comma(c.Chunks), how, comma(c.FilesWithChecksum), comma(c.Files))
}

// comma formats a count with thousands separators.
func comma(n int) string { return humanize.Comma(int64(n)) }

// emptyUploadReason explains an upload that records no files (#1046).
const emptyUploadReason = "this upload's manifest records no files (an upload of an empty directory, " +
	"or one whose files weren't captured)"

// structureOnlyCount renders the structure-only counter for the chunk summary
// line, only when there is one (#1334).
func structureOnlyCount(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(", %d structure checked only", n)
}

// structureOnlyNote is the PASS line's note on chunks that had only their
// structure checked (#1334), or "" when none did.
func structureOnlyNote(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("; %d chunk(s) record no checksum, so only their structure was checked", n)
}

// archivedCount renders the archived counter for a summary line, only when
// there is one, so the line reads as before in the common case.
func archivedCount(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(", %d archived (need a restore)", n)
}

// validateChainDataset checks the merged dataset of an incremental chain
// (#1046). Each version passed the single-manifest validator already; what it
// can't see is whether the merged view is backed by objects the chain records.
// So every file of the dataset must name its object (S3Key), and that object
// must be a chunk of some version, or a direct-upload object of a version that
// stores its files one object per file. This replaced a hard-coded
// "dataset-completeness: true".
func validateChainDataset(chain []*manifest.Manifest, merged *manifest.Manifest) *manifest.ValidationResult {
	res := &manifest.ValidationResult{Valid: true, Checks: map[string]bool{"chain-structure": true}}
	stored := make(map[string]bool)
	for _, v := range chain {
		for _, c := range v.Chunks {
			stored[c.S3Key] = true
		}
		if len(v.Chunks) == 0 {
			for _, f := range v.Files {
				if f.S3Key != "" {
					stored[f.S3Key] = true
				}
			}
		}
	}
	complete := true
	for i, f := range merged.Files {
		switch {
		case f.S3Key == "":
			res.AddError(fmt.Sprintf("file[%d].s3_key", i), "non-empty", "",
				fmt.Sprintf("File %s names no stored object", f.Path))
			complete = false
		case !stored[f.S3Key]:
			res.AddError(fmt.Sprintf("file[%d].s3_key", i), "a chunk or direct object of a version in the chain", f.S3Key,
				fmt.Sprintf("File %s is stored in %s, which no version of the chain records", f.Path, f.S3Key))
			complete = false
		}
	}
	res.Checks["dataset-completeness"] = complete
	return res
}

// checkRebalancedFiles runs manifest.CheckRebalancedFiles on each manifest of
// chain, as stored, read from bucket and prefix, and prints what it found
// (#1940). It reports whether the check failed: a file holds bytes that
// aren't its own (MISBALANCED, #1930), a file at risk can't be vouched for
// (UNRESOLVED), or the check couldn't run. A file whose order can't be told
// and that nothing vouches for is a warning only.
func checkRebalancedFiles(ctx context.Context, c manifest.RebalanceCheckClient, chain []*manifest.Manifest,
	bucket, prefix string, verbose bool) bool {
	var results []*manifest.RebalanceCheckResult
	failed := false
	for _, v := range chain {
		r, err := manifest.CheckRebalancedFiles(ctx, c, v, bucket, prefix)
		if err != nil {
			termsafe.Printf("\n❌ The check of the files a balance before v0.52.0 moved in %s couldn't run: %v\n", v.UploadID, err)
			failed = true
			continue
		}
		results = append(results, r)
	}
	moved := 0
	for _, r := range results {
		moved += r.Unrecorded + len(r.Accepted)
	}
	if moved == 0 {
		return failed
	}
	termsafe.Printf("\n🔎 Files a balance before v0.52.0 moved (#1940): %d\n", moved)
	var unknown, repair, accept []string
	w := termsafe.Stdout() // #3008: each name on its row
	for _, r := range results {
		// #2432: the files a version's mark accepted as unresolved, by
		// balance --repair --accept-unresolved or a prune's compaction, as
		// verify --deep found them before the mark.
		if len(r.Accepted) > 0 {
			termsafe.Printf("   %s: marked checked by %s; accepted as unresolved, as they are: %s\n", r.UploadID,
				r.CheckedBy, linesFor(w, r.Accepted))
		}
		if r.Unrecorded == 0 {
			continue
		}
		switch url := uploadURL(bucket, prefix, r.UploadID); {
		case r.Failed():
			repair = append(repair, url)
		case len(r.OrderUnknown) > 0:
			accept = append(accept, url)
		}
		termsafe.Printf("   %s: %d cleared by when they were balanced, %d by their chunk's mark, %d by their content\n",
			r.UploadID, r.ByOrder, r.ByMark, r.ByContent)
		printMovedRows(w, r, verbose)
		for _, f := range r.OrderUnknown {
			unknown = append(unknown, f.Path)
		}
		if r.Failed() {
			failed = true
		}
	}
	if failed {
		termsafe.Printf("❌ Balanced files FAIL: a balance of a release from v0.31.0 to v0.51.1 of a compacted version could " +
			"store another version's bytes under a file's name (#1930), and these files hold them, or can't be " +
			"vouched for. Restoring a MISBALANCED file restores those bytes. `cargoship balance --repair`, a dry run " +
			"until --execute, points each MISBALANCED file whose original chunk still holds its own bytes back at " +
			"that chunk. Until then, dataset prune and delete refuse the version (older releases don't). Don't " +
			"otherwise balance it either: that can remove those chunks (#1940). For a file it can't repair, if the " +
			"source still holds it, `cargoship sync --force` " +
			"stores a full version with its own bytes. If the bucket has S3 Versioning, the manifest's noncurrent " +
			"version from before the balance names the original chunks.\n")
		for _, url := range repair {
			termsafe.Printf("   cargoship balance %s --repair\n", shellArg(url))
		}
	} else {
		termsafe.Printf("✅ Balanced files PASS\n")
	}
	var accepted []string
	for _, r := range results {
		accepted = append(accepted, r.Accepted...)
	}
	if len(accepted) > 0 {
		termsafe.Printf("⚠️  accepted as unresolved: %d moved files: %s. No check could vouch for or repair them, and "+
			"they were accepted as they are, so their bytes may be another version's (#1930). If the source still "+
			"holds them, `cargoship sync --force` stores a full version with their own bytes (#2432).\n",
			len(accepted), linesFor(w, accepted))
	}
	if len(unknown) > 0 {
		termsafe.Printf("⚠️  order unknown: %d moved files: %s. When the balance ran against the version's compaction can't "+
			"be told (the compaction's backup is gone, archived, or can't be read), and no per-file checksum "+
			"or original chunk vouches for them. If the source still holds them, `cargoship sync --force` stores a "+
			"full version with their own bytes; if the bucket has S3 Versioning, the manifest's noncurrent version "+
			"from before the balance names the original chunks (#1940). Once you accept them, `cargoship balance "+
			"--repair --execute --accept-unresolved` marks the version checked, with them recorded as unresolved, "+
			"so they aren't checked again.\n",
			len(unknown), linesFor(w, unknown))
		for _, url := range accept {
			termsafe.Printf("   cargoship balance %s --repair --execute --accept-unresolved\n", shellArg(url))
		}
	}
	return failed
}

// printMovedRows prints to w the rows verify --deep gives of r, the check of
// the files a balance moved in one version: each MISBALANCED and UNRESOLVED
// file, each whose order is unknown when verbose, and each archived backup.
// Each path and key is on its row (#3008).
func printMovedRows(w io.Writer, r *manifest.RebalanceCheckResult, verbose bool) {
	for _, f := range r.Misbalanced {
		_, _ = fmt.Fprintf(w, "   ✗ %s MISBALANCED: %s (%s%s)\n", termsafe.LineFor(w, f.Path), f.Why, termsafe.LineFor(w, f.Key),
			termsafe.LineFor(w, originOf(f)))
	}
	for _, f := range r.Unresolved {
		_, _ = fmt.Fprintf(w, "   ✗ %s UNRESOLVED: %s (%s)\n", termsafe.LineFor(w, f.Path), f.Why, termsafe.LineFor(w, f.Key))
	}
	if verbose {
		for _, f := range r.OrderUnknown {
			_, _ = fmt.Fprintf(w, "   ⚠ %s ORDER UNKNOWN: %s (%s)\n", termsafe.LineFor(w, f.Path), f.Why, termsafe.LineFor(w, f.Key))
		}
	}
	for _, a := range r.ArchivedBackups {
		_, _ = fmt.Fprintf(w, "   ⚠ %s\n", termsafe.LineFor(w, a))
	}
}

// originOf names the chunk a moved file was compared with, if any.
func originOf(f manifest.MovedFile) string {
	if f.Original == "" {
		return ""
	}
	return "; original " + f.Original
}
