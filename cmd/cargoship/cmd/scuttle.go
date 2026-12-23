package cmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// NewScuttleCmd creates the 'scuttle' command for nuclear deletion
func NewScuttleCmd() *cobra.Command {
	var (
		bucket string
		prefix string
		region string
		force  bool
		dryRun bool
	)

	cmd := &cobra.Command{
		Use:   "scuttle",
		Short: "🚨 NUCLEAR OPTION: Delete every object under a bucket or prefix",
		Long: `🚨 NUCLEAR OPTION: Delete every object under a bucket or prefix.

The scuttle command is the nuclear option that deletes EVERYTHING it lists:
- every object under the prefix (the whole bucket without --prefix; an empty
  --prefix is refused), whether CargoShip wrote it or not
- that includes every upload's manifests, chunks and shards
- This operation is IRREVERSIBLE and PERMANENT (on a versioned bucket it adds
  delete markers; earlier object versions stay until a lifecycle rule or
  another tool removes them)

This command is named after "scuttling a ship" - deliberately sinking your own vessel.
Use this when:
- Decommissioning a test environment
- Cleaning up after development
- Starting fresh with a new bucket structure
- You're absolutely certain you want to delete EVERYTHING

⚠️  EXTREME DANGER WARNING ⚠️
This command requires TRIPLE confirmation unless --force is used.
All data will be permanently destroyed with no recovery option.

Safety features:
- Requires typing the full bucket name to confirm
- Requires typing "SCUTTLE" to confirm deletion
- Shows detailed preview of what will be deleted
- --dry-run to preview without deleting

A direct upload before v0.52.0 to a prefix with an interior // or a . or ..
segment (s3://b/x//y) stored its files under the prefix with those collapsed
(x/y/uploads/<id>/files/), which isn't under the prefix scuttle deletes.
Scuttle doesn't delete them, since that prefix holds the uploads stored there
too. Before it asks to confirm, and in its summary ("Left stored"), it names
each such upload's root there, what it holds, and the scuttle of that root
that deletes it. Run that first: the upload's manifest under the prefix is
what names those files, and once scuttle deletes it, nothing does. A root
that holds an object named like a manifest of the upload stored at the
collapsed prefix may hold that upload's objects, so scuttle names no command
for it, and says they may be that upload's.

A release before v0.44.0 kept the slash after the bucket: it stored an
upload to s3://b//p under /p/uploads/<id>/, its sync of s3://b//p/ under
/p//uploads/<id>/, and a direct upload's files for s3://b//x//y under
/x/y/uploads/<id>/. A v0.44.0-v0.51.1 resume of one stored its manifest under
the prefix (p/uploads/<id>/) and left data in that root, which isn't under
it. While such a root of an upload under the prefix holds objects, scuttle
refuses, in a dry run too, and deletes nothing. It names the root, the
objects there and what to run first. That is the delete of the upload when
its manifest is its own, not one copied or moved from another upload ID,
and records /p, and the root is one S3 listed and the delete deletes:
/p/uploads/<id>/ for /p, /p//uploads/<id>/ for /p/, and /x//y/uploads/<id>/
and /x/y/uploads/<id>/ for /x//y. The delete deletes them too and records
that in the budget store. For any other root it is the scuttle of the root.
An upload is judged by the manifest restore reads, an encrypted one
decrypted with your own KMS access, or by an
interrupted upload's partial manifest; one copied or moved from another
upload ID by the prefix and keys it records. When that can't be read, it
refuses while such a root holds objects or its listing fails, and names the
grant that would tell: s3:ListBucket on /p/uploads/, or kms:Decrypt on the
manifest's key when KMS denied it.

When a budget store exists, what S3 confirms it deleted closes the accrual
ledger's entries of the uploads under the prefix, booking the rest of a
storage class's minimum storage duration for data deleted before it ends. A
prefix inside an upload's root (<prefix>/uploads/<id>/files/sub/) deletes
part of the upload: scuttle lists the rest of its root after the deletion,
and the entry stays open on what is left there. So it does on what an
upload's rooted root (/p/uploads/<id>/) holds when another upload's manifest
there names each object at the size the listing shows: whose they are can't
be told, so scuttle deletes none of them and lists them as not deleted. An
entry recorded with no location, as before v0.52.0, is closed by its upload
ID, unless the upload is also recorded under another location. If that early
deletion takes or keeps a cost budget over its limit, scuttle warns; it
doesn't refuse. An upload's files it leaves under the collapsed prefix keep
its entry open on them, and a "budget reconcile --apply" keeps it open while
their root there holds objects. Scuttle their root first, and this scuttle
closes the entry itself. A scuttle of the root after this one records its
deletion under the collapsed prefix, not the upload's location, so a "budget
reconcile --location" of the upload's location after it closes the entry.
Every object left in that root counts on the entry, in files/ or not,
whatever manifest is there or the upload's manifest records: a name is no
proof of whose an object is, so the entry errs high where they are another
upload's, never low. An upload whose root there can't be listed after the
deletion is left out of the record, with a warning.

Examples:
  # Scuttle all data in a bucket (with triple confirmation)
  cargoship scuttle --bucket my-test-bucket

  # Scuttle only a specific prefix
  cargoship scuttle --bucket my-bucket --prefix test-data/

  # Dry run to see what would be deleted
  cargoship scuttle --bucket my-bucket --dry-run

  # Force scuttle without confirmation (DANGEROUS)
  cargoship scuttle --bucket my-bucket --force
`,
		// #1645: no Args let cobra's legacyArgs accept any positional, so
		// `scuttle --bucket B test-data/` ignored the prefix the user meant and
		// targeted the whole bucket. A positional is a usage error (exit 2).
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// Validate required flags
			if bucket == "" {
				return fmt.Errorf("%w: --bucket is required", ErrUsage) // #1464: a usage error
			}
			// #2315: an empty --prefix was taken as no --prefix, the whole
			// bucket, so `--prefix "$DATASET" --force` with DATASET unset
			// deleted every object in it without asking.
			if prefix == "" && cmd.Flags().Changed("prefix") {
				return fmt.Errorf("%w: --prefix is empty, which would target every object in bucket %s; "+
					"to scuttle the whole bucket, leave --prefix off", ErrUsage, bucket)
			}

			// Load AWS config
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)

			prefix = scuttlePrefix(prefix) // #920: whole path segments only

			// List all objects to delete
			termsafe.Printf("🔍 Scanning S3 bucket: s3://%s/%s\n", bucket, prefix)

			var allObjects []types.Object
			var totalSize int64

			listInput := &s3.ListObjectsV2Input{
				Bucket: aws.String(bucket),
			}
			if prefix != "" {
				listInput.Prefix = aws.String(prefix)
			}

			paginator := s3list.NewListObjectsV2Paginator(s3Client, listInput)
			for paginator.HasMorePages() {
				page, err := paginator.NextPage(ctx)
				if err != nil {
					return fmt.Errorf("failed to list objects: %w", err)
				}

				allObjects = append(allObjects, page.Contents...)
				for _, obj := range page.Contents {
					if obj.Size != nil {
						totalSize += *obj.Size
					}
				}
			}

			if len(allObjects) == 0 {
				termsafe.Println("✅ No objects found to delete")
				return nil
			}
			// #2135: what a direct upload before #2052 stored under the
			// prefix with its // or . or .. collapsed, which isn't under it.
			listed := func(yield func(string) bool) {
				for _, o := range allObjects {
					if !yield(aws.ToString(o.Key)) {
						return
					}
				}
			}
			kept := cleanedRootsKept(ctx, s3Client, bucket, prefix, listed)
			if err := refuseUnlistedCleaned(bucket, prefix, kept); err != nil {
				return err // #2656
			}
			// #2161 review: and what a release before v0.44.0 stored of a
			// direct upload to s3://b//x//y under /x/y/uploads/<id>/, which
			// it refuses to leave, in a dry run too.
			// #2141 (c) review: an encrypted manifest is read as restore
			// reads it, with the caller's own KMS access.
			// #2755: and a rooted root another upload's manifest there names
			// the objects of is left, its objects named, and counted on the
			// upload's entries, which stay open on them.
			rootedKept, err := refuseRootedSweep(ctx, s3Client, s3SweepManifests(s3Client, kms.NewFromConfig(cfg)), bucket, prefix,
				listed)
			if err != nil {
				return err
			}

			// Show what will be deleted
			termsafe.Printf("\n🚨 NUCLEAR DELETION WARNING 🚨\n\n")
			termsafe.Printf("   Bucket:           %s\n", bucket)
			if prefix != "" {
				termsafe.Printf("   Prefix:           %s\n", prefix)
			} else {
				termsafe.Printf("   Prefix:           (ALL OBJECTS IN BUCKET)\n")
			}
			termsafe.Printf("   Region:           %s\n", cargoconfig.ClientBucketRegion(s3Client, bucket))
			termsafe.Printf("   Objects:          %s objects\n", humanize.Comma(int64(len(allObjects))))
			termsafe.Printf("   Total Size:       %s\n", humanize.Bytes(uint64(totalSize)))
			termsafe.Println()

			// Show sample of what will be deleted
			termsafe.Println("📋 Sample of objects to be deleted:")
			sampleSize := 10
			if len(allObjects) < sampleSize {
				sampleSize = len(allObjects)
			}
			for i := 0; i < sampleSize; i++ {
				obj := allObjects[i]
				termsafe.Printf("   - %s (%s)\n",
					aws.ToString(obj.Key),
					humanize.Bytes(uint64(aws.ToInt64(obj.Size))))
			}
			if len(allObjects) > sampleSize {
				termsafe.Printf("   ... and %s more objects\n", humanize.Comma(int64(len(allObjects)-sampleSize)))
			}
			termsafe.Println()
			printKeptCleaned(termsafe.Stdout(), bucket, kept, budgetStoreExists())
			printKeptRooted(termsafe.Stdout(), bucket, rootedKept, budgetStoreExists())
			left := leftStoredLine(kept, rootedKept...)

			// Dry run - just show what would be deleted
			if dryRun {
				termsafe.Printf("🔍 Dry run - would delete %s objects (%s)\n",
					humanize.Comma(int64(len(allObjects))),
					humanize.Bytes(uint64(totalSize)))
				return nil
			}

			// Triple confirmation (unless --force)
			if !force {
				reader := bufio.NewReader(os.Stdin)

				// Confirmation 1: Bucket name
				termsafe.Printf("⚠️  CONFIRMATION 1/3: Type the bucket name to confirm: ")
				response1, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("failed to read confirmation: %w", err)
				}
				if strings.TrimSpace(response1) != bucket {
					termsafe.Println("❌ Bucket name mismatch. Scuttle cancelled.")
					return ErrSilent // #1464: nothing deleted, so not exit 0
				}

				// Confirmation 2: SCUTTLE
				termsafe.Printf("⚠️  CONFIRMATION 2/3: Type 'SCUTTLE' (all caps) to confirm: ")
				response2, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("failed to read confirmation: %w", err)
				}
				if strings.TrimSpace(response2) != "SCUTTLE" {
					termsafe.Println("❌ Confirmation failed. Scuttle cancelled.")
					return ErrSilent
				}

				// Confirmation 3: Final warning
				termsafe.Printf("\n⚠️  FINAL WARNING: You are about to PERMANENTLY DELETE:\n")
				termsafe.Printf("   - %s objects\n", humanize.Comma(int64(len(allObjects))))
				termsafe.Printf("   - %s of data\n", humanize.Bytes(uint64(totalSize)))
				termsafe.Printf("   - From bucket: %s\n", bucket)
				if prefix != "" {
					termsafe.Printf("   - Under prefix: %s\n", prefix)
				}
				if left != "" {
					termsafe.Printf("   - Not deleted, outside the prefix: %s\n", left)
				}
				termsafe.Printf("\n   This operation is IRREVERSIBLE.\n")
				termsafe.Printf("   All data will be PERMANENTLY DESTROYED.\n\n")
				termsafe.Printf("⚠️  CONFIRMATION 3/3: Type 'yes' to proceed: ")

				response3, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("failed to read confirmation: %w", err)
				}
				if strings.TrimSpace(strings.ToLower(response3)) != "yes" {
					termsafe.Println("❌ Final confirmation failed. Scuttle cancelled.")
					return ErrSilent
				}
			}

			// Delete all objects
			termsafe.Printf("\n🗑️  Scuttling %s objects...\n", humanize.Comma(int64(len(allObjects))))
			termsafe.Println("   This may take a while...")
			startTime := time.Now()

			// #1473: what S3 confirms deleted closes the accrual entries of
			// the uploads under the prefix, located or not (#1941 review,
			// F1), from this listing and one made after the deletion.
			// #2135: with what kept holds of them counted left. #2216: and
			// what is left of an upload whose root holds the prefix, outside
			// it (deletionRecord.listOutside).
			var rec *deletionRecord
			if budgetStoreExists() {
				before := make(map[string]listedObject, len(allObjects))
				for _, o := range allObjects {
					before[aws.ToString(o.Key)] = listedObjectOf(o)
				}
				swept := bindKeptCleaned(kept)
				swept.rooted = heldRootedOf(rootedKept) // #2755
				rec = listBeforeSweep(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, cost.CloseScuttle, before, swept)
			}
			var confirmed []string
			defer func() { rec.record(ctx, termsafe.Stdout(), cmd.ErrOrStderr(), confirmed) }()

			// #2037: each key's result is asked for, as delete's are (#2035,
			// deleteKeyBatches): a key counts as deleted only when the answer
			// lists it so, or a HEAD finds it gone. In Quiet mode the answer
			// lists only the keys S3 couldn't delete, so an empty 200 from a
			// store that deleted nothing read as every object deleted, and
			// scuttle said it was complete. A batch whose request fails doesn't
			// stop the others.
			size := make(map[string]int64, len(allObjects))
			for _, o := range allObjects {
				size[aws.ToString(o.Key)] = aws.ToInt64(o.Size)
			}
			deletedCount := 0
			errorCount := 0
			shown := 0
			var freed int64

			for i := 0; i < len(allObjects); i += manifest.DeleteBatch {
				end := min(i+manifest.DeleteBatch, len(allObjects))
				keys := make([]string, 0, end-i)
				for _, o := range allObjects[i:end] {
					keys = append(keys, aws.ToString(o.Key))
				}
				done, failed, err := deleteKeyBatches(ctx, s3Client, bucket, keys, 0, nil)
				if err != nil {
					termsafe.Printf("⚠️  Error deleting batch %d-%d: %v\n", i, end, manifest.DeleteCause(err))
					errorCount += len(keys)
					continue
				}
				confirmed = append(confirmed, done...)
				deletedCount += len(done)
				for _, k := range done {
					freed += size[k]
				}
				// #2089 review: the lines shown are those of the keys counted. A
				// refusal whose key XML misread names no key sent, and was shown
				// even when the key sent was gone, above "Scuttle complete!".
				left := manifest.Unconfirmed(keys, done, failed)
				errorCount += len(left)
				for _, e := range left {
					if shown < 10 { // Only show the first few errors to avoid spam
						termsafe.Printf("   ⚠️  Error: %s: %s\n", aws.ToString(e.Key), aws.ToString(e.Message))
					}
					shown++
				}

				// Progress update every 5000 objects
				if deletedCount%5000 == 0 || end == len(allObjects) {
					percent := float64(deletedCount) / float64(len(allObjects)) * 100
					termsafe.Printf("   Deleted %s/%s objects (%.1f%%)...\n",
						humanize.Comma(int64(deletedCount)),
						humanize.Comma(int64(len(allObjects))),
						percent)
				}
			}

			duration := time.Since(startTime)

			// #1029: keys S3 refused used to end in "Scuttle complete!" and exit 0.
			if errorCount > 0 {
				termsafe.Printf("\n⚠️  Scuttle incomplete!\n")
			} else {
				termsafe.Printf("\n✅ Scuttle complete!\n")
			}
			termsafe.Printf("   Objects deleted:  %s objects\n", humanize.Comma(int64(deletedCount)))
			if errorCount > 0 {
				termsafe.Printf("   Errors:           %d errors\n", errorCount)
			}
			termsafe.Printf("   Space freed:      %s\n", humanize.Bytes(uint64(freed)))
			termsafe.Printf("   Duration:         %s\n", duration.Round(time.Millisecond))
			termsafe.Printf("   Bucket:           %s\n", bucket)
			if prefix != "" {
				termsafe.Printf("   Prefix:           %s\n", prefix)
			}
			if left != "" {
				termsafe.Printf("   Left stored:      %s\n", left)
			}

			if errorCount > 0 {
				termsafe.Printf("\n⚠️  Warning: %d objects failed to delete, or their delete wasn't confirmed: each may still be "+
					"stored and billed. You may need to re-run scuttle.\n", errorCount)
				return fmt.Errorf("scuttle incomplete: %d of %d object(s) could not be deleted", errorCount, len(allObjects))
			}

			return nil
		},
	}

	cmd.Flags().StringVarP(&bucket, "bucket", "b", "", "S3 bucket name (required)")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "S3 prefix to delete (left off: the entire bucket; an empty prefix is refused)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVar(&force, "force", false, "Skip ALL confirmations (EXTREMELY DANGEROUS)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be deleted without actually deleting")

	if err := cmd.MarkFlagRequired("bucket"); err != nil {
		panic(fmt.Sprintf("failed to mark bucket flag as required: %v", err))
	}

	return cmd
}

// scuttlePrefix makes a --prefix match a whole path segment (#920). S3 prefixes
// are raw string prefixes, so "backup" also matched "backup-2024/...", and
// scuttle deleted another dataset's objects. A trailing "/" limits it to
// backup/... .
func scuttlePrefix(p string) string {
	if p == "" || strings.HasSuffix(p, "/") {
		return p
	}
	return p + "/"
}
