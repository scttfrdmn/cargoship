package cmd

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

var (
	balanceFormat    string
	balanceThreshold float64
	balanceProfile   string
	balanceRegion    string
	balanceExecute   bool
	balanceDryRun    bool
	balanceTagChunks bool
	balanceYes       bool
	balanceRepair    bool
	balanceAccept    bool
	balanceTrust     bool // --trust-plaintext-manifest (#2614)
	// balanceTrustKeys is --trust-manifest-key (#2614 review). NewBalanceCmd
	// empties it: pflag sets a Var flag's value only when it is given.
	balanceTrustKeys manifestKeys
)

// balanceFailureHelp is the paragraph of balance's help on a failed
// --execute: what it deletes and keeps, and, of a manifest write S3 may yet
// store, what it leaves that no manifest names, and when to run it again
// (#3160, the #3177 review, rounds 2 and 3).
const balanceFailureHelp = `When --execute fails before the updated manifest is stored, it deletes the
new chunks it wrote, and the previous manifest stays as it was. Each run's
new chunks have keys of their own, so its cleanup can't delete another run's,
and a retry writes new ones. When the manifest's write fails but S3 may still
store it (no answer, a timeout, or a 5xx), or the manifest can't be read back,
it deletes nothing. A new chunk it keeps, or can't delete, is named in the
error. Don't delete one by hand: the manifest S3 may yet store names it.
Whichever way that write goes, chunks are left that no manifest names, and
billed: the chunks the run vacated that no other upload names, if S3 stores
it, or its new chunks, if it doesn't. The error gives the count and bytes of
each. When the write was conditional on the manifest the run read, run
balance --execute again to rebalance the upload from the manifest stored
then; it deletes neither. When it wasn't, as S3 gave no ETag for that
manifest, the write may still land and replace the manifest a run again
stores, which then names chunks that run deleted, so the error says to wait
first, until nothing under the upload's root has been written for 15
minutes.`

// NewBalanceCmd creates the balance command for analyzing shard balance
func NewBalanceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "balance <s3://bucket/prefix/uploads/upload-id>",
		Short: "Analyze shard balance for an uploaded dataset",
		Long: `Analyze and rebalance shard distribution for a CargoShip upload.

This command downloads the manifest for an upload and analyzes the distribution
of files across shards. It identifies imbalanced shards and can automatically
rebalance them by redistributing files.

An upload is considered imbalanced if the largest shard is more than 2x the average
shard size (configurable with --threshold).

Since v0.55.0 balance counts and moves only the upload's own files. A version
dataset prune compacted lists the files of the versions it merged, each in a
shard of the upload that stored it: balance leaves them where they are, and
the analysis says how many (#2659). Before, it took their shard IDs for the
version's own, moved some of them, writing their bytes again under the
version's root and deleting the other upload's chunks it vacated, and never
counted one in a shard past the version's shard count. It refuses, before
reading a chunk or writing anything, a compacted or an incremental version whose
manifest names an object whose key names no upload under its prefix
(uploads/<id>/): it can't tell whether that entry is the version's own or
another version's, and it deletes the chunks it vacates. It tells a compacted
version by the entries of the versions it merged, by what a compaction since
v0.55.0 records in its manifest, and by the backup dataset prune keeps beside
it (manifest.json.gz.pre-compact.bak), which it HEADs for a manifest with such
a key that records no compaction. A HEAD that fails other than as a missing
object's leaves that unknown: the analysis warns and goes on, a dry run says
--execute would be refused, shows no plan, and exits 1, and --execute
refuses, exit 1; --repair and --repair --execute do the same only for a
repair that changes the manifest, and otherwise warn and go on. S3 answers a
HEAD of a missing key with 403 to a caller without s3:ListBucket on the
bucket, so a role that balances such a version needs s3:ListBucket. Every
entry of an upload, or of a full version a sync stored, is its own, whatever
its key.

Since v0.57.0 --execute and --dry-run refuse, before they plan anything, a
chunk the manifest names as the upload's own that may be another's: one
outside the upload's own uploads/<id>/; or one whose key the balance reads
it at is in the root of another upload whose manifest is there, or in, or
beside, an upload root nested in the upload's own, or in an upload root
outside it the chunk is read in, that holds what CargoShip writes in an
upload's root (a manifest, a chunk, a file under files/, or, outside, a
multipart upload, or an object at a key no CargoShip run writes), as an
upload still storing there does before it saves its manifest. What such a
root outside holds of what a run writes there, a chunk exactly as a run
names one (shard-N/chunk-M or shard-N/chunk-rebalance-M, N and M without
leading zeros, .tar.zst or .tar), or a multipart upload of a balance's
chunk, may instead be this upload's own leftovers, from a balance that
failed before #1781, or the chunks a balance since v0.57.0 vacated there and
kept, which can't be told from another upload's under the same ID. The
refusal names every one, with the command that checks it, and the keys there
this upload reads, to keep. It says to keep each chunk too: another upload,
or a dataset's compacted version, may still name one a balance vacated
(#2781), so such an upload isn't balanced while they are there. For a
multipart upload, it says how to tell it is a leftover, and to leave them
all if any isn't, or you can't tell; only then does it give the command that
aborts each, by its exact key and upload ID, which removes no stored object
(#3079). A file under files/ or a manifest there, or a multipart upload of
one or of an upload's chunk, which no balance writes, is another upload's,
and refuses it outright, even where the manifest reads a chunk, as no
CargoShip manifest does. So does a multipart upload open at a key the
manifest reads a chunk at, and an object or a multipart upload at any other
key, or whose key or upload ID holds a control character or isn't UTF-8,
which the refusal shows escaped, with no command (#3079): the refusal names
the first ten of those, and gives no command that removes them. A multipart
upload elsewhere counts as an object at its key does. The key a chunk is
read at is its own when S3 lists it there; otherwise it is each other key a
balance may read it at (its pre-#1012 twin under PREFIX//, or its key before
#1637), and each is checked. --execute checks again, before it writes
anything, any other key S3 then gives a chunk at, listing afresh where it
is, and refuses as the check before the plan does. To tell, they list the
upload's roots and each root a chunk may be read in (s3:ListBucket, and
s3:ListBucketMultipartUploads for a root outside the upload's), and refuse
when they can't, naming the prefixes to allow (#3010). A manifest rewritten
by anyone who may write under the prefix can name another dataset's chunk,
which a balance moved into the upload and deleted, exit 0. No flag gets past
it. Just before --execute deletes the chunks it vacated, it keeps, naming
each, any outside the upload's own roots, as one it read at its key before
#1637 is, which another upload or a dataset's compacted version may store
there, and any in, or beside, an upload root nested in them that holds what
CargoShip writes in one (#2877); and all of them when it can't list those
roots. The rebalanced manifest names none of them, so no later balance
deletes them: check each, as the warning says, and remove it by hand.

The check can't see three things (#3079). The first is a manifest planted
under the upload's ID that names exactly the chunks an upload still storing
in a root outside has written there, until that upload stores anything else
there. The second is something stored where a chunk is read after the check
lists that root. The third is an upload root nested in the upload's own that
is beside a read key only once path.Join cleans it, if that root appears
after the plan. None of them lets it delete another upload's chunk unseen,
but the rebalanced manifest can then name another dataset's files. So before
--execute, check that the manifest is genuine: aws s3api head-object on it
shows when it was last written, and CloudTrail's PutObject events for its key
show who wrote it, which should be your own upload, sync or balance. Make
sure nothing else writes under the upload's root while it runs, or under the
bucket root's uploads/<id>/ for an upload under the prefix uploads. Run
--dry-run first.

--execute writes the new chunks in the storage class of the chunks they come
from. It refuses, before writing anything, an upload whose chunks it reads are
in GLACIER, DEEP_ARCHIVE or an INTELLIGENT_TIERING archive tier (restore them
first) or in more than one class (an --auto-tier upload). It deletes the chunks
it vacates, and S3 bills deleting a chunk before its class's minimum storage
duration (30 days for STANDARD_IA and ONEZONE_IA, 90 for GLACIER_IR) for the
days remaining: --dry-run estimates that charge, and --execute asks before it
(--yes skips the question; with no terminal to ask on, it refuses, exit 2).

With a budget store, --execute records what it did once the updated manifest
is stored. The new chunks open an accrual entry of their own, named by their
chunk IDs, at the current price, with a fresh minimum storage duration and
the balance's requests. What S3 confirms deleted of the chunks it vacated
closes the entry each was in, booking any early deletion: the upload's own,
or an earlier balance's. It warns when that takes or keeps a cost budget
over its limit, and never refuses. A balance whose manifest isn't stored
records nothing, and budget reconcile counts any new chunks it kept in the
upload's own entry, reported as unattributed.

` + balanceFailureHelp + `

SIGINT (Ctrl-C) or SIGTERM stops --execute too. Before the updated manifest's
write, at the question or while it writes chunks, it deletes the new chunks it
wrote, leaves the manifest as it was, and exits 130 for SIGINT or 143 for
SIGTERM. A signal while the write is in flight reads the manifest back, as a
write with no answer does: when S3 stored it, the balance stands, as below;
when S3 refused the write, or it was never sent, the new chunks are deleted;
otherwise S3 may still store it, so the new chunks are kept and named. Either
way the manifest read back is as it was, and it exits 130 or 143. Once the
manifest is stored, the balance stands: it finishes removing the chunks it
vacated (given up to a minute after the signal), warns that the signal arrived
after the manifest was stored, and exits 0, or 1 when what follows fails. A
signal that arrives as the run fails on its own doesn't make that failure an
interruption: it exits 1 with the run's own error, and says the signal
arrived. A second signal ends it at once, which can leave the new chunks it
wrote, named by nothing, or, once the manifest is stored, the chunks it
vacated.

--execute stores the updated manifest only if it is still the one the run
read (an S3 conditional write), so of two overlapping runs on one upload only
the first to store its manifest succeeds. The other finds the manifest
changed: it deletes the new chunks it wrote and no vacated chunk, leaves the
manifest as the first run stored it, and exits 1, saying another balance
changed the manifest and to run balance again. When another command, such as a
prune of the version or a delete, removed the upload meanwhile, it says so, and
that there is nothing to run again. When the store gave no ETag for the
manifest, there is nothing to condition the write on: it is a plain one, and
balance warns that it can't check for another run.

--repair repairs what a balance of a release from v0.31.0 to v0.51.1 did to
a version prune had compacted (#1940). Such a balance could read a file it
moved from another version's chunk, and store those bytes as the file
(#1930). --repair checks each file such a balance moved, as verify --deep
does, and points each one that holds another version's bytes (MISBALANCED)
back at its original chunk: the chunk of the version that holds it with the
bytes its per-file checksum records or, with none, with its size and mtime
(to the second). Restore then reads its own bytes and header again. With no
checksum, a file is pointed back only when the chunk it was moved into
provably holds another version's bytes: a size other than the file's, or the
bytes of another copy of the file the version lists. A same-size copy stored
in the same second can be another version's once the file's own chunk is
gone, and the moved file may hold its own bytes. That proves what the chunk
it was moved into holds, not that the copy pointed back at is the file's
own, which its size and mtime still pick: with its own chunk gone, a file
stored again at the same size within a second is pointed at another
version's copy, and the version marked, when its content went back to an
older version's, or the chunk it was moved into holds another size. Where
that matters, keep per-file checksums (the default, unless
--no-file-checksums): with them, --repair picks the copy by its bytes. It
writes no data object, and the chunk the file was moved into stays listed,
so prune and delete reclaim it.
A file its content vouches for records its original chunk, so it isn't
checked again. Once each moved file is cleared or repaired, the version is
marked checked, and a second run changes nothing. A file it can neither vouch
for nor repair (an UNRESOLVED or ORDER UNKNOWN file, or a MISBALANCED one it
can't repair) leaves the version unmarked; --accept-unresolved marks it
checked with those recorded as unresolved. A version marked checked isn't
checked again, so the mark also lets dataset prune and delete, which refuse
a version with such files since v0.54.0 (#1940), remove it and the chunks
those files' repair would need, and a balance without --repair rebalance it;
verify --deep reports the files the mark records.

Since v0.54.0, --execute and --dry-run check the upload for such files
first, as dataset prune and delete do (#2450), unless --threshold calls it
balanced, when nothing is moved. Since v0.55.0 neither is one that no move
of a whole file makes less imbalanced, which a balance leaves as it is
(#2658). An upload with a file verify --deep fails (MISBALANCED or
UNRESOLVED) is refused, before anything is written, until
--repair --execute repairs it or marks it checked: a balance deletes the
chunks it vacates, which can hold such a file's own bytes, the ones its
repair reads. One with a file whose order can't be told (ORDER UNKNOWN) is
refused until --accept-unresolved, and then rebalanced with the file still
reported by verify --deep. A dry run shows its plan, and says the balance
would be refused, exit 1, as it does of a copied or moved upload, which
--execute refuses.

--execute, --dry-run and --repair refuse, exit 1, an upload read from its
encrypted manifest whose content records no manifest encryption: CargoShip
seals only a manifest that records it, so another writer stored it (#2463).
Since v0.55.0 --repair of a compacted or an incremental version whose manifest
names an object whose key names no upload under its prefix keeps the shard
statistics the manifest records, and says so, rather than recount them from
the version's own entries, which can't count that object. It moves each file
it repairs in them, out of the shard it was counted in and into the one a
recount counts it in, and prints each move. It still repairs and marks it.

Since v0.55.0, --execute, --dry-run and --repair also judge the upload's
version chain as a read of it does, and as sync judges the chain it builds
on, by how its manifests and data are stored, before anything is planned or
written (https://github.com/scttfrdmn/cargoship/issues/2614): a plaintext
manifest of data under a KMS key must be stored under that key, as
CargoShip has stored one since v0.44.0. --execute and --repair --execute
refuse one that isn't, exit 1, with nothing changed: someone who may write
to the bucket but not use the key may have stored it, with its encryption
left out, to have balance rewrite the upload's chunks outside KMS and delete
the ones under the key. A dry run shows its plan, or its report, and says
the run would be refused, exit 1. --trust-plaintext-manifest takes such a
manifest as genuine, as readers read it with that flag, for reading only,
and --trust-manifest-key trusts a change of key, as readers do. A flag's
effect is per run: a run it lets a manifest through stores what it writes
of it (the rebalanced or repaired manifest) as that manifest is stored, so a
read without the flag refuses it after as before (refused, exit 1, where S3
reports no encryption for that manifest, which a dry run says too), and --execute refuses an
upload whose data is stored under a KMS key when --trust-plaintext-manifest
let its manifest through, as it would write its new chunks as the bucket
stores objects by default. So does --execute such a run when that default is
SSE-KMS or DSSE-KMS and the manifest isn't stored with it under its key: its
new chunks would be under the key and its manifest outside it, which every
read after, and balance without the flag, refuses. It reads the default then
(s3:GetEncryptionConfiguration), and a dry run says --execute would refuse,
exit 1. A run the flag lets nothing through is as one without it. A version the upload builds on that a release before v0.44.0
stored under /PREFIX/uploads/ is read there, as sync reads it; one that
isn't there, or isn't a manifest the chain can use (its bytes, read in
full, aren't one, or it records another upload or dataset), is refused, as
sync refuses it, and no flag gets past that: store that version's manifest
again, or write a full version (sync --force). Anything else that stops a
read of one, as when S3 or KMS refuses or throttles it, or its response is
cut short, where it is stored now or where a release before v0.44.0 stored
it, is no refusal: the run fails with that error, exit 1, a dry run too. So does a failed HEAD of how its data, or
a manifest a trust flag let through, is stored, where nothing is refused; a
HEAD of its data S3 denies is judged by the key its manifest records, as a
read judges it. This costs a GET of each manifest the version builds on, and
a HEAD or two of each version's data.

Since v0.55.0, --execute also judges each chunk it moves files out of, by
the HEAD that reads its storage class before anything is written, and
refuses, exit 1, with nothing changed, one stored under a KMS key its new
chunks wouldn't be stored under: it writes them as the bucket stores objects
by default, which it reads then (s3:GetEncryptionConfiguration), and
resolves a key that default names by an alias, or the AWS managed key aws/s3
it stands for when it names none, with kms:DescribeKey, once a run, to
compare. The guard judges an upload by a few of its objects, and an upload
whose first chunks are outside KMS and the rest under a key, as a resume
before v0.51.0 that added the key left one, had the rest rewritten outside
the key. A dry run says --execute would refuse, and exits 1. One that can't
tell, as when S3 fails a read or the role may not make it, says the storage
class is unknown, and why, which --execute would fail on, and goes on: it
says every refusal it found, exit 1 for any. A signal interrupts a dry run,
exit 130 or 143, as it does --execute.

--repair is a dry run unless --execute. --execute stores the repaired
manifest only if it is still the one the run read, removes a pre-#1012 copy
of it, as --execute does, and reads it back to check it. Run on a version
already marked, it removes a pre-#1012 copy a failed run left. It keeps a
copy S3 stored after the manifest, and says why: a release before v0.44.0
may have stored it since, as the only manifest that names its chunks. A dry
run exits 1 when it finds a MISBALANCED or an UNRESOLVED file; --execute
exits 1 when an UNRESOLVED file, or a MISBALANCED one it can't repair, is
left that the version's mark doesn't record. An ORDER UNKNOWN file is a warning, exit 0, as
in verify --deep. --format json reports what it found and did.

Examples:
  # Analyze shard balance only (read-only)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718

  # Show what would be rebalanced without executing
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --dry-run

  # Execute rebalancing (redistributes files across shards)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --execute

  # Check with custom threshold (3x instead of 2x)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --threshold 3.0

  # Output as JSON
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --format json

  # Show what --repair would repair, then repair it (#1940)
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --repair
  cargoship balance s3://my-bucket/data/uploads/20261201-a1b2c3d4e5f60718 --repair --execute`,
		Args:    cobra.ExactArgs(1),
		PreRunE: refuseBalanceJSONRebalance,
		RunE:    runBalance,
	}

	cmd.Flags().StringVarP(&balanceFormat, "format", "f", "table", "Output format (table, json); json reports the analysis, or --repair's report, not --dry-run or --execute")
	cmd.Flags().Float64Var(&balanceThreshold, "threshold", 2.0, "Imbalance threshold: the largest shard over the average (max/avg ratio), 1 or more")
	cmd.Flags().StringVar(&balanceProfile, "profile", "", "AWS profile to use"+awsProfileNote)
	cmd.Flags().StringVar(&balanceRegion, "region", "", regionFlagUsage)
	cmd.Flags().BoolVar(&balanceExecute, "execute", false, "Execute rebalancing (modifies data)")
	cmd.Flags().BoolVar(&balanceDryRun, "dry-run", false, "Show rebalancing plan without executing")
	cmd.Flags().BoolVar(&balanceTagChunks, "tag-chunks", false, tagChunksFlagHelp) // #1077
	cmd.Flags().BoolVar(&balanceYes, "yes", false, "With --execute, don't ask before deleting chunks younger than their storage class's minimum storage duration, which S3 bills as an early deletion")
	cmd.Flags().BoolVar(&balanceRepair, "repair", false, "Repair the files a balance before v0.52.0 moved that hold another version's bytes, pointing each back at its original chunk (#1940); a dry run unless --execute")
	addTrustPlaintextManifestFlag(cmd, &balanceTrust) // #2614
	balanceTrustKeys = nil
	addTrustManifestKeyFlag(cmd, &balanceTrustKeys) // #2614 review
	cmd.Flags().BoolVar(&balanceAccept, "accept-unresolved", false, "With --repair, mark the version checked although some moved files can be neither vouched for nor repaired, recording them as unresolved; the mark also lets dataset prune and delete remove the version, and balance rebalance it. With --execute or --dry-run, rebalance an upload with moved files whose order can't be told (ORDER UNKNOWN)")

	// Mark execute and dry-run as mutually exclusive
	markExclusive(cmd, "execute", "dry-run") // #3026: --execute=false is no use of it

	return cmd
}

// refuseBalanceJSONRebalance refuses --format json with --dry-run or
// --execute (#1461). The rebalance report is text only, so --format json
// printed text tables on stdout where a script expected JSON. --format json
// reports the read-only analysis.
func refuseBalanceJSONRebalance(cmd *cobra.Command, _ []string) error {
	if err := refuseBalanceRepairFlags(cmd); err != nil {
		return err
	}
	f, _ := cmd.Flags().GetString("format")
	// #1940: --repair's report is JSON with --format json, a dry run or not.
	if repair, _ := cmd.Flags().GetBool("repair"); f != "json" || repair {
		return nil
	}
	for _, mode := range []string{"dry-run", "execute"} {
		if on, _ := cmd.Flags().GetBool(mode); on {
			return fmt.Errorf("%w: --format json reports the balance analysis only, and --%s prints a text report; "+
				"drop --format json, or drop --%s for the JSON analysis", ErrUsage, mode, mode)
		}
	}
	return nil
}

func runBalance(cmd *cobra.Command, args []string) error {
	s3URL := args[0]

	// #1651: a max/avg ratio is never below 1, so a threshold under 1 called
	// every upload imbalanced, and a NaN called none.
	if !(balanceThreshold >= 1) || math.IsInf(balanceThreshold, 1) {
		return fmt.Errorf("%w: --threshold must be 1 or more (the largest shard over the average), got %v", ErrUsage, balanceThreshold)
	}

	// Parse S3 URL to extract bucket, prefix, and upload ID
	// Expected format: s3://bucket/prefix/uploads/upload-id
	bucket, fullPrefix, err := parseBalanceS3URL(s3URL)
	if err != nil {
		return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1463
	}

	// Extract upload ID and prefix from full path
	// Format: prefix/uploads/upload-id
	uploadID, prefix, err := extractUploadID(fullPrefix)
	if err != nil {
		return fmt.Errorf("%w: invalid upload path: %w (expected format: prefix/uploads/upload-id)", ErrUsage, err)
	}
	// #1463: checked only after the manifest had been read and analysed.
	if balanceFormat != "table" && balanceFormat != "json" {
		return fmt.Errorf("%w: unsupported --format %q (want table or json)", ErrUsage, balanceFormat)
	}

	// #1994: the command's context, which runRebalancing cancels on SIGINT or
	// SIGTERM. It was context.Background(), with no signal handling.
	ctx := cmd.Context()
	if ctx == nil { // the command was not run through Execute
		ctx = context.Background()
	}

	// Load AWS configuration (#986: --region, else AWS_REGION / the profile,
	// else the bucket's region)
	awsCfg, err := loadAWSConfigForProfile(ctx, balanceProfile, balanceRegion, bucket)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Create S3 client
	s3Client := newS3Client(awsCfg)
	kmsClient := newKMSClient(awsCfg, s3Client, bucket)

	// #894: with --format json, stdout is the JSON report alone.
	progress := termsafe.Stdout()
	if balanceFormat == "json" {
		progress = termsafe.Stderr()
	}

	// Download manifest (decryption-aware: handles --encrypt-manifest uploads, #479)
	_, _ = fmt.Fprintf(progress, "📥 Downloading manifest from s3://%s/%s/uploads/%s/\n", bucket, prefix, uploadID)

	m, src, err := readBalanceManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(progress, "✓ Manifest loaded: %d files across %d shards\n\n", m.TotalFiles, m.ShardCount)

	// The review of #2665, round 4: whether dataset prune compacted the
	// version, which only the backup it keeps beside it says
	// (manifest.NoteCompactionBackup).
	bak, err := manifest.NoteCompactionBackup(ctx, s3Client, m, bucket, prefix)
	// The review of #2665, round 5: a HEAD that fails but as a missing
	// object's leaves that unknown. S3 answers a HEAD of a missing key with
	// 403 to a caller without s3:ListBucket, so a read-only role that had
	// the analysis in v0.54.0 got a refusal. The analysis, which writes
	// nothing, warns and goes on as before; a dry run says its --execute
	// would be refused, and exits 1; --execute refuses.
	// Round 6, finding 3: --repair --execute refuses only a repair that
	// changes the manifest (runBalanceRepair), as its dry run says.
	var unknown *manifest.CompactionBackupUnknownError
	switch {
	case errors.As(err, &unknown):
		if balanceExecute && !balanceRepair {
			return fmt.Errorf("refusing to balance %s, so nothing was changed: %w", uploadID, err)
		}
		if !balanceDryRun && !balanceRepair {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠ %v. The analysis takes every entry of the manifest for its "+
				"upload's own, as v0.54.0 did, and --execute would be refused\n\n", err)
		}
	case err != nil:
		return fmt.Errorf("refusing to balance %s, so nothing was changed: %w", uploadID, err)
	}
	switch n, _ := manifest.UnattributedEntries(m); {
	case bak != "":
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "🔗 dataset prune compacted %s (its backup is s3://%s/%s), so its manifest may "+
			"list other uploads' entries\n\n", uploadID, bucket, termsafe.Line(bak))
	case m.Compaction != nil && n > 0:
		// Round 6, finding 1: since v0.55.0 a compaction records itself,
		// which says so as the backup does, where it changes whose an
		// entry is.
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "🔗 dataset prune compacted %s (its manifest records it, by v%s at %s), so its "+
			"manifest may list other uploads' entries\n\n", uploadID, termsafe.Line(m.Compaction.CargoshipVersion),
			m.Compaction.CompactedAt.UTC().Format(time.RFC3339))
	}

	// #2463: a manifest read from its encrypted object whose content records
	// no manifest encryption, which CargoShip never seals, is refused before
	// anything is planned or written. Balance judged it by its content: a
	// dry run planned it, and --execute and --repair --execute wrote their
	// chunks and failed at the manifest's write.
	if balanceExecute || balanceDryRun || balanceRepair {
		if err := refuseUnclaimedSeal([]*manifest.Manifest{m}, map[string]manifest.ManifestSource{m.UploadID: src},
			balanceReads); err != nil {
			return balanceSealRefusal(m.UploadID, err)
		}
	}

	// The review of #2466: a dry run of a copy says the run would be
	// refused, as it does of a version the run refuses (#2450). It showed
	// its plan and exited 0.
	var relocated error
	if balanceExecute || balanceDryRun {
		relocated = refuseRelocatedRebalance(m, bucket, prefix, balanceRepair)
	}
	if balanceExecute {
		if relocated != nil {
			return relocated
		}
		// #2090: a manifest that records no bucket is this bucket's
		// (refuseRelocatedRebalance), so it records this one before it is
		// stored: the write goes to the bucket the manifest records.
		if m.Bucket == "" {
			m.Bucket = bucket
		}
	}

	// sayRefused says each of refusals, what a run without --execute found
	// --execute would refuse, and reports whether there was one. The #2641
	// review, round 9: before any error such a run fails with after it
	// found them (round 8, 3). --execute returns each as it finds it.
	sayRefused := func(refusals ...error) bool {
		text, run := cmd.OutOrStdout(), "balance --execute"
		if balanceRepair {
			run = "balance --repair --execute"
			if balanceFormat == "json" {
				text = cmd.ErrOrStderr() // #894: stdout is the JSON report alone
			}
		}
		found := false
		for _, why := range refusals {
			if why != nil {
				found = true
				_, _ = fmt.Fprintf(text, "\n⛔ This %s would be REFUSED: %v\n", run, why)
			}
		}
		return found
	}

	// #2614: and the version's chain is one a read trusts, before anything
	// is planned or written. --execute and --repair --execute refuse; a dry
	// run says the run would be refused. The #2641 review, round 8, 2: a
	// read of the chain S3 or KMS failed is no refusal, but the run's error,
	// in a dry run too. Round 9: so is a read of how it is stored.
	var untrusted error
	var trusted bool
	var guard *manifest.ManifestStorageGuard
	var unread *balanceChainUnread
	if balanceExecute || balanceDryRun || balanceRepair {
		if trusted, guard, untrusted = judgeBalanceChain(ctx, cmd.ErrOrStderr(), s3Client, kmsClient, bucket, prefix, m,
			src, balanceTrust, balanceTrustKeys, balanceRepair); untrusted != nil &&
			(balanceExecute || errors.As(untrusted, &unread)) {
			sayRefused(relocated)
			return untrusted
		}
	}
	// The #2641 review, round 4: a trust flag's effect is per run. What a
	// run it let the manifest through stores of it is stored as that
	// manifest is, so a read without the flag refuses it after as before.
	// Round 5, B4: found in a dry run, and by --repair without --execute,
	// too, which say the run would be refused.
	var store []manifest.WriteOption
	var unstorable error
	var storedAs *manifest.StoredSSE // how the manifest trust let through is stored; nil for none
	if trusted {
		asRead, err := balanceStoredAs(ctx, s3Client, bucket, m.UploadID, src)
		switch {
		case err != nil && (balanceExecute || errors.As(err, &unread)):
			sayRefused(relocated, untrusted)
			return err
		case err != nil:
			unstorable = err
		default:
			store, storedAs = []manifest.WriteOption{manifest.StoredUnder(asRead)}, &asRead
		}
	}
	// #2654: and a repair of a chain let through with no flag is stored as
	// its data, or its manifest object, is found stored, not under a key only
	// the manifest's content records (repairStoredUnder). The #2840 review,
	// 5: worked out only once there is a repair to store, so a run with
	// nothing to repair reads nothing more than before. Round 2, 3: and in a
	// dry run with a repair to store, which says --execute would be refused.
	var storeAs func(context.Context) ([]manifest.WriteOption, error)
	if balanceRepair && !trusted && guard != nil {
		storeAs = func(ctx context.Context) ([]manifest.WriteOption, error) {
			sse, err := repairStoredUnder(ctx, cmd.ErrOrStderr(), guard, s3Client, bucket, m, src)
			if err != nil || sse == nil {
				return nil, err
			}
			return []manifest.WriteOption{manifest.StoredUnder(*sse)}, nil
		}
	}

	if balanceRepair {
		err := runBalanceRepair(ctx, cmd, m, src, s3Client, kmsClient, bucket, prefix,
			balanceRepairOptions{execute: balanceExecute, accept: balanceAccept, json: balanceFormat == "json",
				store: store, storeAs: storeAs, refused: errOrNil(unknown)})
		if !sayRefused(untrusted, unstorable) {
			return err
		}
		if err != nil && !errors.Is(err, ErrSilent) {
			return err // the #2641 review, round 8, 3: after the refusals it found
		}
		return ErrSilent
	}

	// #2630: a version that holds no files, such as a deletion-only one
	// (#1018), which records only the paths it deletes, has no shards to
	// balance. The analysis failed, exit 1, "manifest has no shards", as if
	// the version were broken, and so did a dry run or --execute. The #2698
	// review: and records no chunks, so a damaged manifest that records
	// chunks but no files or shards still fails, as before.
	if len(m.Shards) == 0 && len(m.Files) == 0 && len(m.Chunks) == 0 {
		return balanceNothing(cmd, m, relocated, untrusted, unstorable)
	}

	// If execute or dry-run, perform rebalancing
	if balanceExecute || balanceDryRun {
		// The #2641 review, round 8, 3: a dry run says what it found
		// --execute would refuse before any error it then fails with, which
		// returned before it, unsaid. --execute returns each as it finds it,
		// so it has none to say.
		var refusal, moved, encrypted, foreign error
		// Round 6, nit: with the backup unknown, a plan takes every entry
		// for the upload's own, which may be wrong, so none is shown.
		backup := errOrNil(unknown) // round 5: --execute refuses it
		said := func() bool {
			return sayRefused(relocated, foreign, refusal, backup, untrusted, unstorable, moved, encrypted)
		}
		// #3010: and no chunk the manifest names as the upload's own may be
		// another's, at its key or any other key a balance may read it at:
		// outside its roots, in the root of an upload whose manifest is
		// stored there, or in, or beside, a nested upload root that holds
		// what CargoShip writes in one, before anything is planned. A
		// planted manifest had --execute move such a chunk's files and
		// delete it. --execute refuses; a dry run says it would, as it says
		// a check it couldn't make (the review of #2665, round 5), and so
		// does a listing that fails. A copy is refused as one
		// (refuseRelocatedRebalance), which says why.
		//
		// The #3010 review, round 3, 3: the key it asks about for a chunk is
		// the one the balance reads it at: its own, when S3 lists it there,
		// and otherwise each other key it may read it at. A chunk S3 then
		// gives at a key it didn't ask about is asked about there, before
		// anything is written (reads.readElsewhere).
		var reads *chunkReadCheck
		if relocated == nil {
			reads = newChunkReadCheck(s3Client, bucket, prefix, m, src)
			foreign = reads.refuse(ctx)
			if balanceExecute && foreign != nil {
				return foreign
			}
		}
		// #2450: checked as prune and delete check a version (#2432), before
		// anything is written. --execute refuses; a dry run shows its plan,
		// and says the run would be refused.
		g, err := checkBalanceMisbalanced(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), s3Client, m, src, bucket, prefix,
			balanceThreshold, balanceAccept)
		if err != nil {
			said()
			return err
		}
		refusal = g.refusal("balance", balanceMisbalancedWhy)
		if balanceExecute && refusal != nil {
			return refusal
		}
		// The #2641 review, round 5, B3: a dry run that finds --execute
		// would refuse to move files out of a KMS key says so with the
		// rest, exit 1.
		if backup == nil {
			if err := runRebalancing(ctx, cmd, m, src, s3Client, kmsClient, bucket, prefix, uploadID, balanceDryRun,
				storedAs, reads, store...); err != nil {
				var would *balanceWouldRefuse
				if !errors.As(err, &would) {
					said()
					return err
				}
				moved, encrypted = would.err, would.encrypted
			}
		}
		if !said() {
			return nil
		}
		if backup != nil {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No plan is shown: whose each entry is can't be told until that "+
				"HEAD succeeds\n")
		}
		return ErrSilent
	}

	// Otherwise, just analyze balance
	balance, err := pipeline.AnalyzeShardBalance(m, balanceThreshold)
	if err != nil {
		return fmt.Errorf("failed to analyze balance: %w", err)
	}

	// Output results
	switch balanceFormat {
	case "json":
		return outputBalanceJSON(balance)
	case "table":
		pipeline.PrintShardBalance(balance)
		return nil
	default:
		return fmt.Errorf("unsupported format: %s", balanceFormat)
	}
}

// judgeBalanceChain refuses the balance of m, the manifest of the upload a
// balance reads, read from src in bucket under prefix, when its version
// chain isn't one a read of it trusts (#2614), judged by chainJudge as sync
// judges the chain it builds on, which reads no data. Balance --execute
// rewrites the files m names into new chunks, deletes the chunks it vacates,
// and stores m again, and --repair --execute stores m again, all on m's
// word, and refused an upload under a KMS key only by what m's content
// records (#903). So a manifest stored again by anyone who may PutObject,
// with its encryption left out, had the upload's chunks rewritten outside
// KMS and those under the key deleted. The chain is read as sync reads it,
// each manifest m builds on with a GET, decrypted with kmsClient, which also
// resolves an alias a version records its data key by; one a release before
// v0.44.0 stored under the rooted prefix is read there (#2486). A version of
// it that can't be read is refused, as sync refuses it, and no flag gets
// past that: the versions below a version with no data of its own are what
// it is judged by. trust is --trust-plaintext-manifest, trustKeys
// --trust-manifest-key. warn gets the guard's notes.
//
// The #2641 review, round 8, 2: a read of the chain that S3 or KMS failed
// (chainReadFailed), as when it refuses or throttles it, says nothing of the
// manifest, and its error is a *balanceChainUnread, not that refusal, whose
// advice is for a manifest that is gone or isn't one.
//
// The #2641 review: trust takes a plaintext manifest as genuine for what a
// read of it does, and balance doesn't write on that word over data under a
// KMS key, as the guard finds it stored (ManifestStorageGuard.DataKey),
// whatever the manifest's content records (balanceKMSRefusal). Round 4: a
// flag's effect is per run. trusted is whether the guard let a manifest
// through on request on this run (ManifestStorageGuard.TrustUsed), as its
// notes say. What the run then stores of it is stored as it was read
// (balanceStoredAs), so a later read without the flag refuses it as before,
// and --execute is refused over data under a KMS key only then: with the
// flag passed and nothing for it to let through, as for a genuine upload
// under the bucket's default KMS key, --execute was refused. --repair
// --execute stores the repair as the manifest was stored, and writes no
// data, so it is refused for neither.
//
// g is the guard that judged the chain, for how a run stores what it writes
// (repairStoredUnder, #2654); nil when err isn't.
func judgeBalanceChain(ctx context.Context, warn io.Writer, s3Client *s3.Client, kmsClient *kms.Client, bucket,
	prefix string, m *manifest.Manifest, src manifest.ManifestSource, trust bool, trustKeys []string,
	repair bool) (trusted bool, g *manifest.ManifestStorageGuard, err error) {
	j := newChainJudge(s3Client, kmsClient, bucket, prefix, trust, trustKeys)
	srcs := map[string]manifest.ManifestSource{m.UploadID: src}
	chain, err := j.resolve(ctx, m, srcs, nil)
	if err != nil && chainReadFailed(err) {
		return false, nil, &balanceChainUnread{err: fmt.Errorf("unable to balance %s, so nothing was changed: a read of "+
			"its version chain, which balance judges as a read does before it writes, failed: %w", m.UploadID, err)}
	}
	if err != nil {
		return false, nil, fmt.Errorf("refusing to balance %s, so nothing was changed: its version chain, which balance "+
			"judges as a read does before it writes, can't be read: %w. No flag gets past this: store that "+
			"version's manifest again where it was, or write a full version of the dataset (sync --force), which "+
			"builds on none, and balance that", m.UploadID, err)
	}
	g, err = j.judge(ctx, warn, chain, srcs, balanceReads)
	if guardReadFailed(err) {
		return false, nil, &balanceChainUnread{err: fmt.Errorf("unable to balance %s, so nothing was changed: a read of "+
			"how its version chain is stored, which balance judges as a read does before it writes, failed: %w",
			m.UploadID, err)}
	}
	if err != nil {
		return false, nil, fmt.Errorf("refusing to balance %s, so nothing was changed: its version chain isn't one a read "+
			"trusts, and balance would rewrite the files it names into new chunks, delete the chunks it vacates, and "+
			"store its manifest again, on its word: %w", m.UploadID, err)
	}
	plaintext, keys := g.TrustUsed()
	if !plaintext || repair {
		return plaintext || keys, g, nil
	}
	return true, g, balanceKMSRefusal(ctx, g, bucket, m)
}

// repairStoredUnder returns how balance --repair --execute stores the
// repair of m, and a dry run says it would (the #2840 review, round 2, 3),
// read as src from bucket, of a chain g judged and let through
// with no trust flag, when that isn't as the manifest's content records
// (#2654): nil when the evidence is stored as the content's write stores it
// (applyManifestSSE). The evidence is how the data the chain's newest
// version decides is found stored (DataKey), and, with none of it found
// under a KMS key, how the manifest object is: the key the content records
// shows only that whoever wrote that manifest chose it, and the guard
// judges the chain by where its data is found. The repair of a manifest
// stored under the data's key, recording another, was stored under that one
// with the operator's credentials, so every read after took it as written
// by someone who may use the key. A sealed manifest's key is its envelope's,
// and its repair is stored as before. One whose content records no key is
// repairStoredAsFound's (#2841, (2)), which warns on warn.
//
// The #2840 review: a read of how the data or the manifest object is stored
// that S3 failed is the run's error (*balanceChainUnread), as balanceStoredAs
// reads it, and anything else that shows no key a refusal, both with nothing
// changed (1). So is an object S3 reports no encryption for, which stored
// as the bucket stores objects by default could be under any key (2), and
// a data object stored again since the guard found it. One stored
// otherwise than the content's write stores it, aws:kms under that key with
// no Bucket Key, is stored so: aws:kms:dsse and an S3 Bucket Key too (4),
// and SSE-KMS that names no key, as a store may report it, with its
// algorithm and S3's default key for it (round 2, 2), never the key the
// content records, nor single-layer for dual-layer. Round 1 stored that
// under the content's key, which is #2654's hole on such a store.
func repairStoredUnder(ctx context.Context, warn io.Writer, g *manifest.ManifestStorageGuard,
	s3Client s3.HeadObjectAPIClient, bucket string, m *manifest.Manifest,
	src manifest.ManifestSource) (*manifest.StoredSSE, error) {
	if m.Encryption != nil && m.Encryption.ManifestEncrypted {
		return nil, nil
	}
	if m.Encryption == nil || m.Encryption.DataKMSKeyID == "" {
		return repairStoredAsFound(ctx, warn, g, s3Client, bucket, m, src), nil
	}
	recorded := m.Encryption.DataKMSKeyID
	lead := fmt.Sprintf("its manifest records the KMS key %s for its data, which balance --repair stores the repair "+
		"under only when its data, or its manifest object, is found stored under it", termsafe.Line(recorded))
	object, enc, err := g.DataKey(ctx)
	if guardReadFailed(err) {
		return nil, &balanceChainUnread{err: fmt.Errorf("unable to repair %s, so nothing was changed: %s, and a read "+
			"of how its data is stored failed: %w", m.UploadID, lead, err)}
	}
	if err != nil {
		return nil, fmt.Errorf("refusing to repair %s, so nothing was changed: %s, and how its data is stored can't "+
			"be shown: %w", m.UploadID, lead, err)
	}
	key := src.Key
	if object != "" {
		key = object
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil && chainReadFailed(err) {
		return nil, &balanceChainUnread{err: fmt.Errorf("unable to repair %s, so nothing was changed: %s, and a HEAD "+
			"of s3://%s/%s, to tell how that is stored, failed: %w", m.UploadID, lead, bucket, termsafe.Line(key), err)}
	}
	if err != nil {
		return nil, fmt.Errorf("refusing to repair %s, so nothing was changed: %s, and reading how s3://%s/%s is "+
			"stored failed: %w", m.UploadID, lead, bucket, termsafe.Line(key), err)
	}
	sse := reportedSSE(head)
	switch {
	case object == "" && src.ETag != "" && aws.ToString(head.ETag) != src.ETag:
		return nil, fmt.Errorf("refusing to repair %s, so nothing was changed: another command stored its manifest "+
			"s3://%s/%s again since balance read it; run balance --repair again", m.UploadID, bucket,
			termsafe.Line(src.Key))
	case storedAgain(object, sse, enc):
		return nil, fmt.Errorf("refusing to repair %s, so nothing was changed: s3://%s/%s, whose key showed its "+
			"data's, %s, isn't stored under it now: it was stored again since; run balance --repair again", m.UploadID,
			bucket, termsafe.Line(key), termsafe.Line(enc.KMSKeyID))
	}
	switch {
	case sse.Algorithm == "":
		return nil, fmt.Errorf("refusing to repair %s, so nothing was changed: %s, and S3 reports no encryption for "+
			"s3://%s/%s. Stored as the bucket stores objects by default, the repair could be under its data's KMS "+
			"key, which every read after would trust. Store the manifest again with the encryption it is to have "+
			"(SSE-S3), then balance --repair again", m.UploadID, lead, bucket, termsafe.Line(key))
	case sse.Algorithm == types.ServerSideEncryptionAwsKms && !sse.BucketKey &&
		manifest.SameStoredKey(sse.KMSKeyID, recorded):
		return nil, nil // as the content's write stores it (applyManifestSSE)
	}
	return &sse, nil
}

// repairStoredAsFound is repairStoredUnder for m, whose content records no
// KMS key for its data, which the content's write stores as the bucket
// stores objects by default (#2841, (2)). Its repair was stored so whatever
// the evidence showed: that of a manifest under its data's key K recording
// none, which a read trusts, was stored outside KMS on a bucket whose
// default isn't K, and every read after refused the dataset. It is stored
// as the same evidence is found stored, as that of one that records a key.
//
// The #2847 review: as best that can be told, never a refusal, as v0.54.0
// refused none. Data whose HEAD failed, S3's refusal included, or found
// stored over, or stored again since the guard found it, shows no key, and
// the manifest object is the evidence then. When its HEAD fails too, when
// it was stored again since the read, which the store's condition
// (IfUnchanged) refuses, or when S3 reports no encryption for it, nil
// stores the repair as before, and warn is told so, once, and why.
func repairStoredAsFound(ctx context.Context, warn io.Writer, g *manifest.ManifestStorageGuard,
	s3Client s3.HeadObjectAPIClient, bucket string, m *manifest.Manifest, src manifest.ManifestSource) *manifest.StoredSSE {
	var why []string // what showed no key
	switch object, enc, err := g.DataKey(ctx); {
	case err != nil:
		why = append(why, fmt.Sprintf("how its data is stored can't be shown: %v", err))
	case object != "":
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(object)})
		if err != nil {
			why = append(why, fmt.Sprintf("a HEAD of its data s3://%s/%s failed: %v", bucket, termsafe.Line(object), err))
			break
		}
		sse := reportedSSE(head)
		if !storedAgain(object, sse, enc) {
			return &sse
		}
		why = append(why, fmt.Sprintf("its data s3://%s/%s, found under %s, isn't stored under it now", bucket,
			termsafe.Line(object), termsafe.Line(enc.KMSKeyID)))
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(src.Key)})
	switch {
	case err != nil:
		why = append(why, fmt.Sprintf("a HEAD of its manifest s3://%s/%s failed: %v", bucket, termsafe.Line(src.Key), err))
	case src.ETag != "" && aws.ToString(head.ETag) != src.ETag:
		why = append(why, fmt.Sprintf("its manifest s3://%s/%s was stored again since balance read it", bucket,
			termsafe.Line(src.Key)))
	default:
		if sse := reportedSSE(head); sse.Algorithm != "" {
			return &sse
		}
		why = append(why, fmt.Sprintf("S3 reports no encryption for its manifest s3://%s/%s", bucket,
			termsafe.Line(src.Key)))
	}
	_, _ = fmt.Fprintf(warn, "Warning: balance --repair stores the repair of %s as the bucket stores objects by "+
		"default, as before v0.55.0: its manifest records no KMS key for its data, and %s\n", m.UploadID,
		strings.Join(why, "; "))
	return nil
}

// balanceChainUnread is judgeBalanceChain's error for a read of the version
// chain that S3 or KMS failed (chainReadFailed): the run's error, in a dry
// run and --repair as with --execute, and no refusal (the #2641 review,
// round 8, 2).
type balanceChainUnread struct{ err error }

// Error implements error.
func (e *balanceChainUnread) Error() string { return e.err.Error() }

// Unwrap returns the read's error.
func (e *balanceChainUnread) Unwrap() error { return e.err }

// readPart is what one part of a read's error shows (readParts).
type readPart int

const (
	// readLabel says what a part is, not why: manifest.ErrManifestUnchecked.
	readLabel readPart = iota
	// readFault is the object's own, and only what readPartOf shows
	// conclusively: it isn't there, its bytes, read in full, aren't a
	// manifest, it is refused (manifest.ErrManifestDowngrade) or stored over,
	// it is under a key its ciphertext isn't, or it is of another upload or
	// dataset.
	readFault
	// readFailed is everything else: a read S3, KMS or the network failed,
	// the run's cancellation, or an error nothing here knows, which says
	// nothing of the object.
	readFailed
)

// readFaults are the verdicts on an object itself that readPartOf takes as
// its fault (the #2641 review, round 11): the guard's, as a read's
// (manifest.trustRefusal's, but the bare ErrEncryptedManifest), and a version
// chain's links to another upload or dataset. Each is a sentinel the error
// wraps, as errors.Is finds it.
var readFaults = []error{manifest.ErrManifestDowngrade, manifest.ErrDataStoredOver, manifest.ErrDataObjectMissing,
	manifest.ErrDataOutsideRecordedKey, manifest.ErrManifestKeyNotTrusted, manifest.ErrUploadIDMismatch,
	manifest.ErrChainDatasetMismatch, manifest.ErrNotThisManifest}

// readParts flattens err into its parts, each Unwrap() error and Unwrap()
// []error down to the first that shows what it is (readPartOf), and returns
// what each shows (the #2641 review, round 10). A part that shows nothing
// and wraps nothing is a read that failed (round 11): a fault is only what
// readPartOf shows, so an error nothing here knows, as the SDK's
// ratelimit.QuotaExceededError joined to a throttled request's, gets no
// advice to remove anything. A *manifest.RootedReadRefusedError is the
// places one manifest may be: its not-found where it is stored now, and
// S3's refusal where a release before v0.44.0 stored it (#2486), which its
// Unwrap leaves out.
func readParts(err error) []readPart {
	return readPartsIn(err, false)
}

// readPartsIn is readParts of err, inSDK set when err is within an error of
// the SDK's, a *smithy.OperationError or *smithy.DeserializationError: one
// of its request, whose response may not have arrived in full.
func readPartsIn(err error, inSDK bool) []readPart {
	if err == nil {
		return nil
	}
	if p, ok := readPartOf(err, inSDK); ok {
		return []readPart{p}
	}
	switch err.(type) {
	case *smithy.OperationError, *smithy.DeserializationError:
		inSDK = true
	}
	var parts []readPart
	switch u := err.(type) {
	case *manifest.RootedReadRefusedError:
		parts = append(readPartsIn(u.NotFound, inSDK), readPartsIn(u.Err, inSDK)...)
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			parts = append(parts, readPartsIn(e, inSDK)...)
		}
	case interface{ Unwrap() error }:
		parts = readPartsIn(u.Unwrap(), inSDK)
	}
	if len(parts) == 0 {
		parts = []readPart{readFailed}
	}
	return parts
}

// readPartOf returns what err itself, not what it wraps, shows, and whether
// it shows anything: S3's or KMS's answer by its code, a cancellation or a
// network error, one of the verdicts of readFaults, or a manifest whose bytes
// don't decode (manifestUndecodable), but within an error of the SDK's
// (inSDK), whose bytes may be a response cut short.
func readPartOf(err error, inSDK bool) (readPart, bool) {
	switch err {
	case context.Canceled, context.DeadlineExceeded:
		return readFailed, true
	case manifest.ErrManifestUnchecked:
		return readLabel, true
	}
	if slices.Contains(readFaults, err) {
		return readFault, true
	}
	if apiErr, ok := err.(smithy.APIError); ok {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return readFault, true // as manifest.IsNotFound
		case "InvalidCiphertextException", "IncorrectKeyException":
			return readFault, true // KMS: the data key isn't the key's
		}
		return readFailed, true
	}
	if _, ok := err.(net.Error); ok {
		return readFailed, true
	}
	if !inSDK && manifestUndecodable(err) {
		return readFault, true
	}
	return 0, false
}

// manifestUndecodable reports whether err, itself, is a decoder's of bytes
// that aren't gzip or JSON: gzip's bad header or checksum, a corrupt deflate
// stream, or JSON that doesn't parse or fit a manifest (the #2641 review,
// round 11). A manifest is decoded once its object is read in full, and a
// read cut short fails as the read, with S3's error, a network error or
// io.ErrUnexpectedEOF, before anything decodes, so these show the object's
// bytes. io.ErrUnexpectedEOF is no such fault anywhere: a gzip stream that
// ends early, and a response cut short, both show it.
func manifestUndecodable(err error) bool {
	if err == gzip.ErrHeader || err == gzip.ErrChecksum {
		return true
	}
	switch err.(type) {
	case flate.CorruptInputError, *json.SyntaxError, *json.UnmarshalTypeError:
		return true
	}
	return false
}

// chainReadFailed reports whether err, from reading one manifest of a
// version chain, is a read S3 or KMS failed rather than a fault of that
// manifest: S3 or KMS refused, throttled or failed the request, the network
// failed it or cut it short, the run was cancelled, or anything else that
// isn't a fault readPartOf shows (the #2641 review, round 11). Its parts are
// of the places that manifest may be (round 10, 1), so it is the manifest's
// fault only when each is: not there, or there and not one the chain can use
// (its bytes don't decode, KMS finds its ciphertext isn't its key's, or it
// records another upload or dataset). A read that failed at any of them
// leaves it unknown. S3 answers a GET of a key that isn't there with AccessDenied to a
// role without s3:ListBucket, so a refusal says nothing of the manifest
// either.
func chainReadFailed(err error) bool {
	return slices.Contains(readParts(err), readFailed)
}

// guardReadFailed reports whether err, of the guard's CheckChain or DataKey,
// is only reads S3 or KMS failed, and no refusal (the #2641 review, round 9).
// Its parts are checks of different objects: CheckChain joins its refusals,
// which wrap manifest.ErrManifestDowngrade, with the HEADs it couldn't make,
// each "manifest.ErrManifestUnchecked: upload ID: S3's error". So one part
// that shows a fault, a refusal, an object that isn't there or data stored
// over, keeps the whole a refusal, however deep it is (round 10, 2), and the
// bare ErrManifestUnchecked, which says what a part is, not why, is passed
// over. nil is no failure.
func guardReadFailed(err error) bool {
	if err == nil || errors.Is(err, manifest.ErrManifestDowngrade) {
		return false
	}
	parts := readParts(err)
	return slices.Contains(parts, readFailed) && !slices.Contains(parts, readFault)
}

// balanceKMSRefusal refuses balance --execute of m when g, the guard that
// judged its chain and let a plaintext manifest of it through on request,
// finds the data it decides stored under a KMS key (DataKey), or can't tell
// how it is stored. Balance --execute writes its new chunks as the bucket
// stores objects by default, and deletes the ones they replace: under the
// key, from a manifest a read took as genuine only on request.
func balanceKMSRefusal(ctx context.Context, g *manifest.ManifestStorageGuard, bucket string, m *manifest.Manifest) error {
	object, enc, err := g.DataKey(ctx)
	if guardReadFailed(err) {
		return &balanceChainUnread{err: fmt.Errorf("unable to balance %s, so nothing was changed: "+
			"--trust-plaintext-manifest takes its manifest as genuine for reading, and balance writes only on data "+
			"it sees stored, and a read of how that is stored failed: %w", m.UploadID, err)}
	}
	if err != nil {
		return fmt.Errorf("refusing to balance %s, so nothing was changed: --trust-plaintext-manifest takes its manifest "+
			"as genuine for reading, and balance writes only on data it sees stored, which it couldn't: %w",
			m.UploadID, err)
	}
	if object == "" || !enc.KMS() {
		return nil
	}
	return fmt.Errorf("refusing to balance %s, so nothing was changed: %w: its data is stored %s (s3://%s/%s), and "+
		"--trust-plaintext-manifest takes its manifest, which a read refuses, as genuine for reading only. Balance "+
		"--execute would write its new chunks as the bucket stores objects by default, and delete the ones they "+
		"replace. Write a version stored under the key first (sync --force writes a full one), then balance it "+
		"without the flag", m.UploadID, manifest.ErrManifestDowngrade, enc, bucket, termsafe.Line(object))
}

// balanceStoredAs returns how the manifest of upload id that balance read as
// src from bucket is stored, which a run a trust flag let it through on
// stores what it writes of it as (the #2641 review, round 4), with SSE-S3
// asked for explicitly kept as such: stored under the bucket's default
// instead, it would be under that default's KMS key, when the bucket has
// one, as dataset prune keeps a backup it stores (the #2638 review, round
// 3). A manifest stored again since the read is refused: the store of it,
// on condition that it is unchanged, would be. So is one S3 reports no
// encryption for, as a store may that reports none (round 5, B4): the zero
// StoredSSE stores what balance writes as the bucket stores objects by
// default, possibly under the data's KMS key, which every read after
// trusts with no flag.
func balanceStoredAs(ctx context.Context, s3Client s3.HeadObjectAPIClient, bucket, id string,
	src manifest.ManifestSource) (manifest.StoredSSE, error) {
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(src.Key)})
	if err != nil && chainReadFailed(err) {
		return manifest.StoredSSE{}, &balanceChainUnread{err: fmt.Errorf("unable to balance %s, so nothing was "+
			"changed: a trust flag let its manifest through, which balance stores again as it is stored, and a HEAD "+
			"of s3://%s/%s, to tell how it is stored, failed: %w", id, bucket, termsafe.Line(src.Key), err)}
	}
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("refusing to balance %s, so nothing was changed: a trust flag let its "+
			"manifest through, which balance stores again as it is stored, and reading how s3://%s/%s is stored "+
			"failed: %w", id, bucket, termsafe.Line(src.Key), err)
	}
	if src.ETag != "" && aws.ToString(head.ETag) != src.ETag {
		return manifest.StoredSSE{}, fmt.Errorf("refusing to balance %s, so nothing was changed: another command "+
			"stored its manifest s3://%s/%s again since balance read it; run balance again", id, bucket,
			termsafe.Line(src.Key))
	}
	sse := reportedSSE(head)
	if sse.Algorithm == "" {
		return manifest.StoredSSE{}, fmt.Errorf("refusing to balance %s, so nothing was changed: a trust flag let "+
			"its manifest through, which balance stores what it writes of it as, and S3 reports no encryption for "+
			"s3://%s/%s. Stored as the bucket stores objects by default, it could be under its data's KMS key, "+
			"which every read after would trust with no flag. Store the manifest again with the encryption it is "+
			"to have (SSE-S3), then balance again", id, bucket, termsafe.Line(src.Key))
	}
	return sse, nil
}

// reportedSSE returns how head, a HEAD of an object, reports it stored, as
// manifest.StoredSSEOf does, with SSE-S3 kept as such, which that returns
// as the zero StoredSSE: stored so, under the bucket's default encryption,
// a manifest would be under that default's KMS key when the bucket has one.
func reportedSSE(head *s3.HeadObjectOutput) manifest.StoredSSE {
	sse := manifest.StoredSSEOf(head)
	if head.ServerSideEncryption == types.ServerSideEncryptionAes256 {
		sse.Algorithm = types.ServerSideEncryptionAes256
	}
	return sse
}

// kmsKeyDescriber resolves a KMS key, an alias to the key it names:
// kms:DescribeKey (keyResolver).
type kmsKeyDescriber interface {
	DescribeKey(ctx context.Context, in *kms.DescribeKeyInput, opts ...func(*kms.Options)) (*kms.DescribeKeyOutput, error)
}

// describerOf returns c as a kmsKeyDescriber, nil for none.
func describerOf(c *kms.Client) kmsKeyDescriber {
	if c == nil {
		return nil
	}
	return c
}

// keyResolver resolves the KMS keys a balance compares with d, each once a
// run (the #2641 review, round 6, 2): refuseMoveOutOfKMS compares each chunk
// it moves files out of with the bucket's default key, and resolved that
// default, an alias or aws/s3, for each, so a balance of 5000 chunks made
// 5000 kms:DescribeKey calls, and KMS throttling them refused it.
type keyResolver struct {
	d    kmsKeyDescriber
	seen map[string]resolvedKey
}

// resolvedKey is what a keyResolver found of a key: its ARN, or the failure.
type resolvedKey struct {
	arn string
	err error
}

// newKeyResolver returns a keyResolver that resolves with d, none for nil.
func newKeyResolver(d kmsKeyDescriber) *keyResolver {
	return &keyResolver{d: d, seen: map[string]resolvedKey{}}
}

// records reports whether recorded, a KMS key the bucket's default
// encryption or a manifest names, is key, the key S3 reports an object
// stored under: by encryption.SameKey, or for an alias, by the key r
// resolves it to, which takes kms:DescribeKey on it. The #2641 review, round
// 5, B2: S3 reports an object stored under the AWS managed key aws/s3 by
// that key's ARN, so a bucket default that names no key, aws/s3, is
// resolved so to compare. A failure to resolve one is kept as its answer
// too, but a cancelled run's isn't.
func (r *keyResolver) records(ctx context.Context, recorded, key string) (bool, error) {
	switch {
	case recorded == "" || key == "":
		return false, nil
	case encryption.SameKey(recorded, key):
		return true, nil
	case !strings.HasPrefix(recorded, "alias/") && !strings.Contains(recorded, ":alias/"):
		return false, nil
	}
	got, ok := r.seen[recorded]
	if !ok {
		got = r.resolve(ctx, recorded)
		if ctx.Err() == nil {
			r.seen[recorded] = got
		}
	}
	if got.err != nil {
		return false, got.err
	}
	return encryption.SameKey(got.arn, key), nil
}

// resolve resolves alias with kms:DescribeKey.
func (r *keyResolver) resolve(ctx context.Context, alias string) resolvedKey {
	if r == nil || r.d == nil {
		return resolvedKey{err: fmt.Errorf("no KMS client to resolve %s with kms:DescribeKey", alias)}
	}
	out, err := r.d.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(alias)})
	if err != nil {
		return resolvedKey{err: fmt.Errorf("resolve KMS key %s, which takes kms:DescribeKey on it: %w", alias, err)}
	}
	if out.KeyMetadata == nil {
		return resolvedKey{}
	}
	return resolvedKey{arn: aws.ToString(out.KeyMetadata.Arn)}
}

// balanceChunkReader is what refuseMoveOutOfKMS reads S3 with: a HEAD of each
// chunk, and the bucket's default encryption.
type balanceChunkReader interface {
	s3.HeadObjectAPIClient
	GetBucketEncryption(ctx context.Context, in *s3.GetBucketEncryptionInput,
		opts ...func(*s3.Options)) (*s3.GetBucketEncryptionOutput, error)
}

// refuseMoveOutOfKMS refuses balance --execute of upload id when one of
// sources, the chunks it moves files out of, which it rewrites into new
// chunks and deletes once vacated, is stored under a KMS key the new chunks
// wouldn't be stored under (the #2641 review, round 4). It HEADs each: the
// guard judges a version by a few of its objects (ManifestStorageGuard), and
// an upload whose first chunks are outside KMS and the rest under a key, as
// a resume before v0.51.0 that added the key left one (#1527), passed it on
// its first ones, and the rest were rewritten as the bucket stores objects by
// default, and deleted under the key, silently. The new chunks are stored so
// (bucketDefaultSSE, read only when a chunk is under a KMS key), all as one,
// so of chunks under two keys one is refused. A chunk outside KMS is
// rewritten as the bucket stores objects, as a balance has always done. It
// costs a HEAD of each chunk a balance moves files out of.
func refuseMoveOutOfKMS(ctx context.Context, client balanceChunkReader, keys *keyResolver, bucket, id string,
	sources []pipeline.SourceChunk) error {
	// The #2641 review, round 6, 1: the errors are wrapped (%w), so a
	// signal that cancels a HEAD is the run's interruption, not a refusal.
	refuse := func(why string, a ...any) error {
		return fmt.Errorf("refusing to balance %s, so nothing was changed: "+why, append([]any{id}, a...)...)
	}
	encs, at, err := encryptionOf(ctx, client, bucket, sources)
	if err != nil {
		return refuse("balance HEADs each chunk it moves files out of, to keep what is under a KMS key under "+
			"it, and the HEAD of s3://%s/%s failed: %w", bucket, termsafe.Line(sources[at].Key), err)
	}
	var def *bucketSSE // the bucket's default encryption, once read
	for i, c := range sources {
		e := encs[i]
		if !isKMSEncryption(e.sse) {
			continue
		}
		key := e.key
		stored := kmsStorage(e.sse, key)
		if def == nil {
			d, err := bucketDefaultSSE(ctx, client, bucket)
			if err != nil {
				return refuse("chunk s3://%s/%s, which --execute moves files out of, is stored with %s, and "+
					"balance writes its new chunks as the bucket stores objects by default, which it couldn't read, "+
					"to tell whether they would be under that key: %w", bucket, termsafe.Line(c.Key), stored, err)
			}
			def = &d
		}
		same := false
		switch {
		case def.algorithm != e.sse:
		case key == "":
			same = encryption.IsAWSManagedS3Key(def.key) // S3 reports the AWS managed key with no key ID
		default:
			if same, err = keys.records(ctx, def.key, key); err != nil {
				return refuse("chunk s3://%s/%s, which --execute moves files out of, is stored with %s, and the "+
					"key the bucket's default encryption names, %s, which balance writes its new chunks under, "+
					"couldn't be resolved to compare. Balance resolves it with kms:DescribeKey, which the role "+
					"needs on that key: %w", bucket, termsafe.Line(c.Key), stored, def.key, err)
			}
		}
		if !same {
			return keyRefusal{refuse("chunk s3://%s/%s, which --execute moves files out of, rewrites into new chunks and "+
				"deletes once no file is left in it, is stored with %s, and balance writes its new chunks as the "+
				"bucket stores objects by default, %s, so the files would be moved out of that key. To keep them "+
				"under it, make it the bucket's default encryption and balance again, or upload the files again "+
				"under it (--kms-key-id)", bucket, termsafe.Line(c.Key), stored, def.desc)}
		}
	}
	return nil
}

// sourceHeads is how many source chunks encryptionOf HEADs at once.
const sourceHeads = 8

// chunkEncryption is how S3 reported a source chunk encrypted: its algorithm,
// and its KMS key for SSE-KMS.
type chunkEncryption struct {
	sse types.ServerSideEncryption
	key string
}

// encryptionOf returns how each of sources is encrypted, in their order: as
// InspectSourceChunks' HEAD of it found (SourceChunk.Headed), and for one it
// didn't HEAD, as a HEAD of it finds, up to sourceHeads at once (the #2641
// review, round 7, 3). refuseMoveOutOfKMS HEADed each chunk again, one at a
// time, just after InspectSourceChunks had HEADed them all: 5,000 chunks
// cost 10,000 HEADs, 5,000 of them in series. err is the first HEAD that
// failed in that order, of sources[at].
func encryptionOf(ctx context.Context, client balanceChunkReader, bucket string,
	sources []pipeline.SourceChunk) (encs []chunkEncryption, at int, err error) {
	encs = make([]chunkEncryption, len(sources))
	errs := make([]error, len(sources))
	sem := make(chan struct{}, sourceHeads)
	var wg sync.WaitGroup
	for i, c := range sources {
		if c.Headed {
			encs[i] = chunkEncryption{sse: c.SSE, key: c.SSEKMSKeyID}
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			head, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(c.Key)})
			if err != nil {
				errs[i] = err
				return
			}
			encs[i] = chunkEncryption{sse: head.ServerSideEncryption, key: aws.ToString(head.SSEKMSKeyId)}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return nil, i, err
		}
	}
	return encs, 0, nil
}

// keyRefusal is a refusal of refuseMoveOutOfKMS or refuseSplitStorage that
// found how the chunks are stored and how balance would store what it
// writes, and refuses that: what a dry run says --execute would refuse (the
// #2641 review, round 7, 2). Any other error of theirs is a failure to find
// that out: a HEAD, the read of the bucket's default, kms:DescribeKey, or
// the run's cancellation.
type keyRefusal struct{ error }

// Unwrap returns the refusal.
func (r keyRefusal) Unwrap() error { return r.error }

// refuseSplitStorage refuses balance --execute of upload id when the
// manifest a trust flag let through, which the run stores again as it is
// stored, storedAs (balanceStoredAs), and the new chunks, which it writes as
// the bucket stores objects by default, would be stored apart: the default
// is SSE-KMS or DSSE-KMS, and the manifest isn't stored with it under its key
// (the #2641 review, round 6, 3). The flag lets a manifest of data outside KMS
// through, outside KMS too, and the run stored its new chunks under the
// default's key: every read after judged data under that key against a
// plaintext manifest outside it and refused the upload, and so did balance
// without the flag. nil for a run no flag let the manifest through
// (storedAs nil). Writing the new chunks as the manifest is stored instead
// would fail partway in a bucket whose policy refuses an object that names
// no KMS key, so it refuses before anything is written. It reads the
// bucket's default encryption, which takes s3:GetEncryptionConfiguration,
// and resolves the key it names with keys when that is an alias.
func refuseSplitStorage(ctx context.Context, client balanceChunkReader, keys *keyResolver, bucket, id string,
	storedAs *manifest.StoredSSE) error {
	if storedAs == nil {
		return nil
	}
	def, err := bucketDefaultSSE(ctx, client, bucket)
	if err != nil {
		return fmt.Errorf("refusing to balance %s, so nothing was changed: a trust flag let its manifest through, which "+
			"balance stores again as it is stored, and it writes its new chunks as the bucket stores objects by "+
			"default, which it couldn't read, to tell whether the two would be stored alike: %w", id, err)
	}
	if !isKMSEncryption(def.algorithm) {
		return nil
	}
	as := sseName(storedAs.Algorithm)
	if storedAs.KMS() {
		as = kmsStorage(storedAs.Algorithm, storedAs.KMSKeyID)
	}
	// The #2641 review, round 10, 3: a store that reports SSE-KMS with no key
	// ID reports the AWS managed key so, as refuseMoveOutOfKMS takes it.
	if storedAs.Algorithm == def.algorithm && storedAs.KMS() && storedAs.KMSKeyID == "" &&
		encryption.IsAWSManagedS3Key(def.key) {
		return nil
	}
	if storedAs.Algorithm == def.algorithm && storedAs.KMS() && storedAs.KMSKeyID != "" {
		same, err := keys.records(ctx, def.key, storedAs.KMSKeyID)
		switch {
		case err != nil:
			return fmt.Errorf("refusing to balance %s, so nothing was changed: a trust flag let its manifest through, "+
				"which balance stores again as it is stored, %s, and it writes its new chunks as the bucket stores "+
				"objects by default, %s, whose key couldn't be resolved to compare. Balance resolves it with "+
				"kms:DescribeKey, which the role needs on that key: %w", id, as, def.desc, err)
		case same:
			return nil
		}
	}
	return keyRefusal{fmt.Errorf("refusing to balance %s, so nothing was changed: %w: a trust flag let its manifest "+
		"through, which balance stores again as it is stored, %s, and it writes its new chunks as the bucket stores "+
		"objects by default, %s. Every read after, and a balance without the flag, would judge those chunks against "+
		"a manifest not stored under their key, and refuse the upload. Once you know the manifest is genuine, store "+
		"it again as the bucket's default stores objects, or upload the files again, and balance without the flag",
		id, manifest.ErrManifestDowngrade, as, def.desc)}
}

// bucketSSE is how a bucket stores an object that names no encryption.
type bucketSSE struct {
	algorithm types.ServerSideEncryption // "" for none
	key       string                     // its KMS key; awsManagedS3Key for SSE-KMS that names none
	desc      string                     // how a refusal says it
}

// bucketDefaultSSE returns how bucket stores an object that names no
// encryption, its default encryption, as bucketDefaultKey reads it, with its
// algorithm: a store that reports none, ServerSideEncryptionConfigurationNotFound
// or NotImplemented, has none.
func bucketDefaultSSE(ctx context.Context, client balanceChunkReader, bucket string) (bucketSSE, error) {
	out, err := client.GetBucketEncryption(ctx, &s3.GetBucketEncryptionInput{Bucket: aws.String(bucket)})
	if err != nil {
		var ae smithy.APIError
		if errors.As(err, &ae) && (ae.ErrorCode() == "ServerSideEncryptionConfigurationNotFoundError" ||
			ae.ErrorCode() == "NotImplemented") {
			return bucketSSE{desc: "with no default encryption"}, nil
		}
		return bucketSSE{}, fmt.Errorf("read the default encryption of bucket %s, which takes "+
			"s3:GetEncryptionConfiguration: %w", bucket, err)
	}
	if c := out.ServerSideEncryptionConfiguration; c != nil {
		for _, r := range c.Rules {
			d := r.ApplyServerSideEncryptionByDefault
			switch {
			case d == nil:
				continue
			case !isKMSEncryption(d.SSEAlgorithm):
				return bucketSSE{algorithm: d.SSEAlgorithm, desc: sseName(d.SSEAlgorithm)}, nil
			case aws.ToString(d.KMSMasterKeyID) == "":
				return bucketSSE{algorithm: d.SSEAlgorithm, key: awsManagedS3Key, desc: kmsStorage(d.SSEAlgorithm, "")}, nil
			}
			key := aws.ToString(d.KMSMasterKeyID)
			return bucketSSE{algorithm: d.SSEAlgorithm, key: key, desc: kmsStorage(d.SSEAlgorithm, key)}, nil
		}
	}
	return bucketSSE{algorithm: types.ServerSideEncryptionAes256, desc: "SSE-S3"}, nil
}

// kmsStorage says how an object stored with alg, SSE-KMS or DSSE-KMS, under
// key is stored, as a refusal says it: under the AWS managed key for none.
func kmsStorage(alg types.ServerSideEncryption, key string) string {
	name := "SSE-KMS"
	if alg == types.ServerSideEncryptionAwsKmsDsse {
		name = "DSSE-KMS"
	}
	if key == "" {
		return name + " under the AWS managed key"
	}
	return name + " under " + key
}

// errOrNil is e as an error, nil for a nil e: a typed nil pointer in an
// error is no nil error.
func errOrNil(e *manifest.CompactionBackupUnknownError) error {
	if e == nil {
		return nil
	}
	return e
}

// balanceNothing says that version m, which holds no files, has no shards
// and records no chunks, has nothing to balance (#2630), exit 0: in the table, or, for the
// analysis, as a balanced --format json report with no shards. A dry run or
// --execute changes nothing. A dry run of a copy still says that --execute
// refuses it (refuseRelocatedRebalance), as it does of a version with shards.
// The merge of #2698 into #2641: so does a dry run of a version whose chain
// a read refuses, or whose trusted manifest balance can't tell how to store
// (#2614): refusals holds each refusal a dry run found, which --execute
// returns before this.
func balanceNothing(cmd *cobra.Command, m *manifest.Manifest, refusals ...error) error {
	why := "nothing to balance: version " + m.UploadID + " holds no chunks"
	if len(m.DeletedPaths) > 0 {
		why += fmt.Sprintf(", only the %d path(s) it deletes", len(m.DeletedPaths))
	}
	if balanceFormat == "json" && !balanceExecute && !balanceDryRun {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), why)
		return outputBalanceJSON(&pipeline.ShardBalance{IsBalanced: true, ShardStats: []pipeline.ShardStats{},
			Recommendation: why})
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "💡 %s\n", why)
	refused := false
	for _, r := range refusals {
		if balanceDryRun && r != nil {
			refused = true
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\n⛔ This balance --execute would be REFUSED: %v\n", r)
		}
	}
	if refused {
		return ErrSilent
	}
	return nil
}

// balanceReads names the upload a balance reads in refuseUnclaimedSeal's
// refusal (#2463), which balanceSealRefusal says of that upload.
var balanceReads = chainRole{name: "the upload this balance reads"}

// balanceSealRefusal is err, refuseUnclaimedSeal's refusal of upload id,
// said of the one upload a balance reads (#2463), in the writers' words
// (unclaimedSealText), which name an upload "of the chain of" the one a
// writer reads, where a balance reads only that upload (the review of
// #2466). It wraps manifest.ErrManifestDowngrade, as err does.
func balanceSealRefusal(id string, err error) error {
	var seal *unclaimedSealError
	if !errors.As(err, &seal) {
		return fmt.Errorf("refusing to balance %s, so nothing was changed: %w", id, err)
	}
	return fmt.Errorf("refusing to balance %s, so nothing was changed: %w: %s", id, manifest.ErrManifestDowngrade,
		unclaimedSealText("upload "+seal.uploadID+", the one this balance reads,", seal.src))
}

// readBalanceManifest reads the manifest of upload uploadID, decryption-aware,
// with the ETag of the object read (#1791 review round 2), so --execute
// stores its updated manifest only if no other run has changed it since
// (manifest.IfUnchanged).
func readBalanceManifest(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string) (*manifest.Manifest, manifest.ManifestSource, error) {
	m, src, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, uploadID,
		manifest.DownloadOptions{ETag: true})
	if err != nil {
		return nil, src, manifestReadError(err) // #2392: once
	}
	return m, src, nil
}

// refuseRelocatedRebalance returns an error when the manifest of uploadID was
// read from somewhere other than the bucket and prefix it records: an upload
// copied or moved there. Rebalancing resolves chunks at the recorded prefix and
// stores the updated manifest at the recorded bucket and prefix, so --execute
// of a copy would rewrite the original's manifest (#1023 for the prefix, #1209
// for the bucket) while moving and deleting chunks where it was read. With
// repair, it refuses --repair --execute, which would store the copy's repair
// as the original's manifest (#2063 review round 1, L1).
func refuseRelocatedRebalance(m *manifest.Manifest, bucket, prefix string, repair bool) error {
	why := copiedUpload(m, "", bucket, prefix)
	if why == "" {
		return nil
	}
	verb, doing := "rebalance", "rebalancing"
	if repair {
		verb, doing = "repair", "repairing"
	}
	// The #3079 review, round 4, 3: what the manifest records, each on one
	// line.
	return fmt.Errorf("refusing to %s %s: %s (a copied or moved upload), and %s would modify the upload at s3://%s/%s",
		verb, m.UploadID, why, doing, termsafe.Line(recordedBucketOf(m, bucket)), termsafe.Line(m.Prefix))
}

// recordedBucketOf is the bucket m records, or bucket, where it was read,
// when it records none.
func recordedBucketOf(m *manifest.Manifest, bucket string) string {
	if m.Bucket == "" {
		return bucket
	}
	return m.Bucket
}

// copiedUpload says how upload m's manifest, read from bucket and prefix,
// isn't the upload it records: a copy or a move of one, to another bucket
// (#1209) or prefix (#1023), or under another upload ID (#1426), whose
// manifest records that ID, relocatedFrom (ManifestSource.RelocatedFrom).
// It is "" when the manifest is where it says. balance --repair refuses
// each: refuseRelocatedRebalance, and readBalanceManifest an upload ID. So
// delete's guard of the files a balance before v0.52.0 moved warns of one,
// rather than refuse what nothing can repair (#2432), and prune's refuses
// it until --accept-unresolved, which accepts its files (#2432 re-review).
func copiedUpload(m *manifest.Manifest, relocatedFrom, bucket, prefix string) string {
	recorded := recordedBucketOf(m, bucket)
	switch {
	case relocatedFrom != "":
		return fmt.Sprintf("its manifest records upload ID %s", termsafe.Line(relocatedFrom))
	case recorded != bucket || strings.Trim(m.Prefix, "/") != strings.Trim(prefix, "/"):
		return fmt.Sprintf("its manifest records s3://%s/%s but was read from s3://%s/%s", termsafe.Line(recorded),
			termsafe.Line(m.Prefix), bucket, prefix)
	}
	return ""
}

// runRebalancing performs the rebalancing operation. It reports on cmd's
// output and asks on its input. src is the manifest object m was read from,
// with its ETag (DownloadOptions.ETag): the updated manifest is stored only
// if that object is unchanged (#1791 review round 2). store says how each
// write of the manifest is stored: as it was read, by a run a trust flag let
// it through (balanceStoredAs); none otherwise. storedAs is that, for such a
// run, which the new chunks must be stored alike with (refuseSplitStorage);
// nil for a run no trust flag let the manifest through. reads is the check
// of the keys the balance reads its chunks at that ran before it planned,
// which asks about any other key S3 gives a chunk at before anything is
// written (chunkReadCheck.readElsewhere, the #3010 review, round 3, 3); nil
// makes one, which asks about each such key.
func runRebalancing(ctx context.Context, cmd *cobra.Command, m *manifest.Manifest, src manifest.ManifestSource,
	s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string, dryRun bool,
	storedAs *manifest.StoredSSE, reads *chunkReadCheck, store ...manifest.WriteOption) (retErr error) {
	if reads == nil {
		reads = newChunkReadCheck(s3Client, bucket, prefix, m, src)
	}
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	// #1994: SIGINT or SIGTERM stops an execution as it stops an upload
	// (#1244). Before the updated manifest is stored, the run deletes the new
	// chunks it wrote, on a context the signal doesn't reach, leaves the
	// manifest as it was, and exits 130 or 143 (interruptedBalance). Once it
	// is stored, the balance stands: the rest runs on the grace context, and
	// the signal is said to have arrived after. There was no handler, so a
	// signal ended the run at once, and the new chunks it had written were
	// left, billed, named by nothing. After the first signal the default
	// handling is back, so a second ends the run at once.
	//
	// The #2641 review, round 7, 2: a dry run too, which HEADs and reads on
	// ctx as it checks what --execute would refuse. With no handler, a
	// context cancelled as it checked was said to be what --execute would
	// refuse: a signal is its interruption, exit 130 or 143, not a finding.
	ctx, caught, stopSignals := signalHandler(ctx)
	// stored is set once the updated manifest is stored. From then on the
	// deferred lateSignalWarning, below, says any signal.
	stored := false
	defer func() {
		stopSignals()
		// #2038 review, Low 2: a signal delivered as the run failed on its
		// own, before the manifest was stored, is caught by this stop. It
		// was never read, so the failure said nothing of it. It is said, as
		// upload says it, and the failure is the run's own.
		if sig := caught(); sig != nil && !stored && retErr != nil && !errors.As(retErr, new(*InterruptedError)) {
			warnSignalOnFailure(errOut, sig, "the balance of "+uploadID)
		}
	}()
	// #1852: a store that gave no ETag leaves the manifest's write nothing to
	// condition on, so it is a plain one.
	if !dryRun && !src.GuardsWriteOf(m, false) {
		_, _ = fmt.Fprintf(errOut, "Warning: S3 gave no ETag for the manifest s3://%s/%s, so this balance can't check "+
			"that no other command, such as another balance or a prune, changed it before the rebalanced one is stored\n",
			bucket, termsafe.Line(src.Key))
	}

	// #1473: an execution's requests are booked on the new chunks' accrual
	// entry, as an upload's are on its own.
	var counter *requestCounter
	if !dryRun {
		counter = &requestCounter{}
		s3Client = countRequests(s3Client, counter)
	}

	// Configure rebalancing. #1531: the new chunks get the class of the chunks
	// they come from, which RebalanceShards finds; they were all STANDARD.
	var confirmErr, elsewhereErr error
	keys := newKeyResolver(describerOf(kmsClient)) // the #2641 review, round 6, 2
	config := &pipeline.RebalanceConfig{
		ImbalanceThreshold: balanceThreshold,
		DryRun:             dryRun,
		S3Client:           s3Client,
		Bucket:             bucket,
		Prefix:             prefix,
		UploadID:           uploadID,
		CompressionType:    m.CompressionType,
		TagChunks:          balanceTagChunks, // #1077: opt-in lifecycle tag on new chunks
		Confirm: func(class types.StorageClass, sources []pipeline.SourceChunk) error {
			// The #2641 review, round 4: before anything is written, none of
			// them is moved out of a KMS key.
			if confirmErr = refuseMoveOutOfKMS(ctx, s3Client, keys, bucket, uploadID,
				sources); confirmErr != nil {
				return confirmErr
			}
			// Round 6, 3: nor stored apart from the manifest a trust flag
			// let through, which a read after would refuse with no way out.
			if confirmErr = refuseSplitStorage(ctx, s3Client, keys, bucket, uploadID, storedAs); confirmErr != nil {
				return confirmErr
			}
			// #1994: a signal at the question stops the run; waiting on the
			// answer, it waited on.
			confirmErr = unlessStopped(ctx, out, func(out io.Writer) error {
				return confirmRebalance(cmd.InOrStdin(), out, class, sources, balanceYes, time.Now())
			})
			return confirmErr
		},
		// #3010 review, round 3, 3: a chunk S3 gives at another key than
		// the one checked before the plan is checked there, before anything
		// is written.
		ReadElsewhere: func(ctx context.Context, key, found string) error {
			elsewhereErr = reads.readElsewhere(ctx, key, found)
			return elsewhereErr
		},
	}

	// Perform rebalancing
	result, err := pipeline.RebalanceShards(ctx, m, config)
	var refused *pipeline.RefusalError
	switch {
	case err == nil:
	case stoppedBySignal(caught(), err):
		// #2038 review, Low 2: only when the signal stopped it. A rebalance
		// that failed on its own as one arrived reports its own failure.
		return interruptedBalance(caught(), uploadID, result, err)
	case elsewhereErr != nil:
		return elsewhereErr // refused before anything was written
	case confirmErr != nil, errors.As(err, &refused):
		return err // refused or declined before anything was written
	default:
		return fmt.Errorf("rebalancing failed: %w", err)
	}

	// The #2641 review, round 8, 1: a dry run a signal arrived in is
	// interrupted, whenever it arrived. RebalanceShards plans without looking
	// at ctx, and a dry run then prints, so one that arrived then ended a run
	// that returned nil, exit 0, its report presented as complete, as the
	// deferred stop says a signal only of a run that failed. v0.54.0's, with
	// no handler, died at once, exit 130.
	signalled := func() error {
		sig := caught()
		if sig == nil {
			return nil
		}
		stopSignals() // as for a balance that moved nothing: ctx says the cause
		return interruptedBalance(sig, uploadID, nil, ctx.Err())
	}
	if dryRun {
		if err := signalled(); err != nil {
			return err
		}
	}

	// Display results
	p("\n📊 Initial Balance:\n")
	pipeline.PrintShardBalance(&result.InitialBalance)

	if dryRun {
		var wouldRefuse error
		p("\n🔍 Dry Run Results:\n")
		p("════════════════════════════════════════\n\n")
		if result.Plan != nil {
			p("Files to move:     %d\n", len(result.Plan.Moves))
			p("Total bytes:       %.2f GB\n", float64(result.Plan.TotalBytes)/(1024*1024*1024))
			p("Chunks affected:   %d\n", result.Plan.ChunksAffected)
			p("Shards affected:   %d\n", len(result.ShardsAffected))
			if err := dryRunStorage(ctx, out, s3Client, kmsClient, bucket, m, result.Plan, storedAs); err != nil {
				switch sig := caught(); {
				case stoppedBySignal(sig, err):
					return interruptedBalance(sig, uploadID, nil, err)
				case !errors.As(err, new(keyRefusal)):
					return err
				}
				wouldRefuse = err
			}
			p("\n💡 %s\n", result.Recommendation)
		} else {
			p("💡 %s\n", result.Recommendation)
		}
		// Round 8, 1: and one that arrived as it printed. The handler is
		// stopped first, so one that arrives after this look isn't drained
		// by the deferred stop unsaid (#2565 review).
		stopSignals()
		if err := signalled(); err != nil {
			return err
		}
		// #2843: and the refusal of an encrypted upload, after its plan, as
		// of a copied or moved one (#903).
		var encrypted error
		if result.Refusal != nil {
			encrypted = errors.New(result.Refusal.Reason)
		}
		if wouldRefuse != nil || encrypted != nil {
			return &balanceWouldRefuse{err: wouldRefuse, encrypted: encrypted}
		}
		return nil
	}

	// Execution mode. RebalanceShards fails whenever the result isn't a
	// success, and has deleted the new chunks then (#1781).
	p("\n✅ Final Balance:\n")
	pipeline.PrintShardBalance(&result.FinalBalance)

	p("\n📝 Summary:\n")
	p("════════════════════════════════════════\n")
	p("Files moved:       %d\n", result.FilesReassigned)
	p("Shards affected:   %d\n", len(result.ShardsAffected))
	if result.StorageClass != "" {
		p("Storage class:     %s\n", result.StorageClass)
	}
	p("Imbalance ratio:   %.2fx → %.2fx\n",
		result.InitialBalance.ImbalanceRatio,
		result.FinalBalance.ImbalanceRatio)
	p("\n💡 %s\n\n", result.Recommendation)

	// #2542: a balance that moved nothing has nothing to store. It stored the
	// manifest it read, unchanged, and, of a version stored at the pre-#1012
	// key, moved it to the normalized one: a write and a delete for nothing,
	// and a prune it overlapped refused, as its manifest had changed (#2525).
	// A signal that stopped it is still said, as it would be had it moved
	// something. #2565 review: the handler is stopped first, as before the
	// store's check (#2002 review), so a signal that lands after the check
	// isn't drained by the deferred stop unsaid; the stop also cancels ctx,
	// so the error ends in its cause, not "<nil>".
	if movedNothing(result) {
		stopSignals()
		if sig := caught(); sig != nil {
			return interruptedBalance(sig, uploadID, result, ctx.Err())
		}
		p("✅ Nothing moved, so the manifest is left as it is\n")
		return nil
	}

	// Upload updated manifest
	p("📤 Uploading updated manifest...\n")
	// #1791 review: the write's attempts are recorded, to tell a write that
	// stored nothing from one that may yet be stored
	// (rebalancedManifestWriteFailed). #3136: as the final manifest's write
	// records them: a 501 is a refusal too (#3138), and an attempt that never
	// connected sent nothing; a 412 or 409 isn't one, nor is a read.
	var attempts pipeline.WriteAttempts
	writeClient := attempts.Client(s3Client)
	// #1791 review round 2: on condition that the manifest is the one this
	// run read. Two overlapping balances each stored theirs, so the last
	// one's left the other's new chunks named by nothing, silently. Now the
	// later write fails with ErrManifestChanged, which stored nothing: no
	// attempt of it was stored, and none still in flight can be. That counts
	// as refused whatever attempts recorded: the 412 that answers a write
	// whose manifest changed, and any earlier attempt that got no answer.
	var sent manifest.SentObject
	ours := manifest.ManifestSource{}
	var readBack *manifest.Manifest
	if werr := m.UploadToS3(ctx, writeClient, true, append([]manifest.WriteOption{manifest.IfUnchanged(src),
		manifest.RecordSent(&sent)}, store...)...); werr != nil {
		refused := attempts.RefusedEach(sent.Bucket, sent.Key) || errors.Is(werr, manifest.ErrManifestChanged)
		var changed bool
		var err error
		if readBack, ours, changed, err = rebalancedManifestWriteFailed(ctx, s3Client, kmsClient, bucket, prefix,
			uploadID, &sent, leftByRebalance(m, src, prefix, result), werr, refused); err != nil {
			// #2038 review, Low 2: when the signal stopped the write.
			if sig := caught(); stoppedBySignal(sig, werr) {
				return &balanceInterruptedError{InterruptedError: &InterruptedError{Signal: sig, UploadID: uploadID},
					stage: "as it stored its updated manifest", cause: err}
			}
			return err
		}
		if changed {
			p("✅ The updated manifest is stored (the response to its write was lost; another command has changed it since)\n")
		} else {
			p("✅ The updated manifest is stored (the response to its write was lost)\n")
		}
	} else {
		ours = manifest.ManifestSource{Bucket: sent.Bucket, Key: sent.Key, ETag: sent.ETag}
	}

	// #1852 review, nit 2: the manifest naming the new chunks is stored, so
	// the rest runs to its end: an interrupt reaches it only a minute later
	// (pipeline.GraceContext). On the interrupted context, the removal of a
	// pre-#1012 copy failed for an upload with none, and the vacated chunks
	// were left, named by nothing.
	interrupted := ctx
	ctx, cancelGrace := pipeline.GraceContext(ctx)
	defer cancelGrace()
	// #1994: a signal from here on doesn't undo the balance, whatever the
	// rest does. It is said once, last. #2002 review: the handler is stopped
	// first, so a signal after the check isn't caught unsaid; and that this
	// run finished what followed is said only when it did.
	grace := ctx
	stored = true
	defer func() {
		stopSignals()
		if sig := caught(); sig != nil {
			_, _ = fmt.Fprintln(errOut, lateSignalWarning(sig, uploadID, retErr, grace))
		}
	}()

	// #1473: the manifest naming the new chunks is stored, so the budget
	// store records them, and what S3 confirms deleted of the vacated chunks,
	// however the rest ends.
	rec := listBeforeRebalance(ctx, errOut, s3Client, bucket, uploadAt{prefix: prefix, id: uploadID}, result, counter,
		len(result.ObsoleteChunkKeys) > 0)
	var confirmed []string
	defer func() { rec.record(ctx, out, errOut, confirmed) }()

	// #1171: a pre-#1012 archive also has the old manifest at the legacy
	// "p//uploads/<id>/" key, which names the chunks deleted below. Remove it
	// first; if that fails, keep the chunks so the old manifest stays valid.
	// refuseRelocatedRebalance ensured the bucket UploadToS3 wrote to (the one
	// the manifest records) is the one it was read from (#1209).
	//
	// #1858 review round 7: RemoveLegacyManifests stores the manifest again
	// when it doesn't read back as stored, on condition that it is still the
	// one this run stored. Another balance that read it, and stored its own
	// between that HEAD and the read-back, had this run's manifest stored
	// over its own, which then named the chunks the other run deleted.
	// #1981 review, F1: when the write's response was lost, ours is what
	// rebalancedManifestWriteFailed read back, with its ETag. Its ETag wasn't
	// known, so the restore was a plain write, and it is just when another
	// command has stored a manifest there that the restore runs.
	current := manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)
	restore := func(ctx context.Context) error {
		return m.UploadToS3(ctx, s3Client, true, append([]manifest.WriteOption{manifest.IfUnchanged(ours)}, store...)...)
	}
	if readBack != nil {
		// #1852 review, nit 4: what is stored isn't known to be this run's
		// manifest: another command's, built on this run's, names chunks
		// this run's doesn't, and not chunks the other run deleted. So the
		// manifest as read back is the one stored again.
		// #2096 review, L2: here, where it was read. The write goes to the
		// bucket a manifest records, and another command's may record
		// another, where #2090's condition, on this bucket, can't apply.
		readBack.Bucket = bucket
		restore = func(ctx context.Context) error {
			return readBack.UploadToS3(ctx, s3Client, true, append([]manifest.WriteOption{manifest.IfUnchanged(ours)},
				store...)...)
		}
	}
	// #2096 review, L2: whether the manifest is being stored again, so a
	// failure of that write isn't said to be one to remove the copy.
	var restoring bool
	legacy, lerr := pipeline.RemoveLegacyManifests(ctx, s3Client, bucket, m.Prefix, m.UploadID, current,
		func(ctx context.Context) error {
			restoring = true
			return restore(ctx)
		})
	for _, key := range legacy {
		p("🧹 Removed the pre-#1012 manifest s3://%s/%s\n", bucket, termsafe.Line(key))
	}
	if lerr != nil {
		_, _ = fmt.Fprintf(errOut, "Warning: %s\n", termsafe.Line(lerr.Error()))
		// #1858 review round 8: once the pre-#1012 copy is removed, nothing
		// of this upload names the vacated chunks: neither the manifest this
		// run stored nor one another command stored over it. Before, it is
		// the copy that still may.
		if len(result.ObsoleteChunkKeys) > 0 && len(legacy) == 0 {
			_, _ = fmt.Fprintf(errOut, "Warning: left the %d vacated chunk(s) in place: an older manifest of this upload may still name them\n",
				len(result.ObsoleteChunkKeys))
		} else if len(result.ObsoleteChunkKeys) > 0 {
			orphanedVacatedChunks(ctx, errOut, s3Client, kmsClient, bucket, prefix, uploadID,
				strings.TrimSuffix(current, "/"+manifest.ManifestFileNameGZ), balanceOwnRoots(prefix, m),
				result.ObsoleteChunkKeys)
		}
		switch {
		case errors.Is(lerr, manifest.ErrManifestChanged) && manifest.IsNotFound(lerr):
			// #1858 review round 8: the If-Match of the restore found no
			// manifest there, so the upload was deleted meanwhile.
			return fmt.Errorf("rebalanced, but the manifest of %s, s3://%s/%s, was deleted while this run removed its "+
				"pre-#1012 copy: another command, such as delete, removed the upload meanwhile, so this run's manifest "+
				"isn't stored again, and the chunks this run vacated are left in place: %w", m.UploadID, bucket,
				termsafe.Line(current), lerr)
		case errors.Is(lerr, manifest.ErrManifestChanged):
			return fmt.Errorf("rebalanced, but another command, such as another balance, stored a manifest of %s while "+
				"this run removed its pre-#1012 copy, so that command's manifest is kept, not this run's, and the "+
				"chunks this run vacated are left in place: %w", m.UploadID, lerr)
		}
		if restoring {
			return fmt.Errorf("rebalanced, but storing the manifest of %s again, once this run removed its pre-#1012 "+
				"copy, failed, so what is at s3://%s/%s now can't be told, and the chunks this run vacated are left in "+
				"place: %w", m.UploadID, bucket, termsafe.Line(current), lerr)
		}
		return fmt.Errorf("rebalanced, but a pre-#1012 manifest of %s could not be removed: %w", m.UploadID, lerr)
	}

	// #903: delete the vacated source chunks only now that the manifest that no
	// longer references them is stored.
	if len(result.ObsoleteChunkKeys) > 0 {
		all, unreadable, lerr := listUploadManifestsChecked(ctx, s3Client, kmsClient, bucket, prefix)
		deletable, warning := vacatedChunksToDelete(errOut, result.ObsoleteChunkKeys, all, unreadable, lerr, uploadID, prefix)
		if warning != "" {
			_, _ = fmt.Fprintf(errOut, "Warning: %s\n", warning)
		}
		// #1715: a vacated chunk is deleted at every key it may be at (its
		// legacy twin, the key it was read at), and S3 answers a delete of a
		// missing key with success, so counting the deletes said "Deleted 2
		// of 2" for one chunk. Count, and delete, the objects that exist, as
		// delete (#1310) and prune (#1454) do.
		vacated := result.ObsoleteChunkKeys
		if present, _, perr := existingObjects(ctx, s3Client, bucket, prefix, vacated, nil); perr != nil {
			_, _ = fmt.Fprintf(errOut, "Warning: couldn't list which of the vacated chunks' keys hold an object, so each "+
				"key is deleted and counted: %v\n", perr)
		} else {
			vacated, deletable = present.only(vacated), present.only(deletable)
		}
		// #3010: nor one outside the upload's own roots, as one read at its
		// key before #1637 is, nor one in, or beside, an upload root nested
		// in them that holds what CargoShip writes in one (#2877), looked
		// for just before the deletes: either may be another upload's, and
		// each is kept, named.
		deletable = keepVacatedOrSay(ctx, errOut, s3Client, bucket, prefix, balanceOwnRoots(prefix, m), deletable)
		deleted, errs := pipeline.DeleteObsoleteChunks(ctx, s3Client, bucket, deletable)
		p("🧹 Deleted %d of %d vacated chunk(s)\n", deleted, len(vacated))
		failed := warnChunkDeletes(errOut, errs)
		for _, k := range deletable {
			if !failed[k] {
				confirmed = append(confirmed, k)
			}
		}
	}
	// #1691: a vacated chunk read at its prior key, where another upload is
	// stored, stays there; say so, as delete and prune do.
	printKeptPriors(out, result.KeptPriorKeys)

	if interrupted.Err() != nil && caught() == nil {
		p("⚠️  Interrupted once the updated manifest was stored, so this run finished what followed first\n")
	}
	p("✅ Rebalancing complete!\n")
	return nil
}

// warnChunkDeletes warns on w of each of errs, the deletes of vacated chunks
// that failed, and returns the keys of the chunks they left. Each warning is
// one line (termsafe.Line): a ChunkDeleteError names its chunk's key as it is
// (the #3079 review, round 4, 4).
func warnChunkDeletes(w io.Writer, errs []error) map[string]bool {
	failed := map[string]bool{}
	for _, err := range errs {
		_, _ = fmt.Fprintf(w, "Warning: %s (left in place; nothing references it)\n", termsafe.Line(err.Error()))
		if de := (*pipeline.ChunkDeleteError)(nil); errors.As(err, &de) {
			failed[de.Key] = true
		}
	}
	return failed
}

// orphanedVacatedChunks warns that the chunks a rebalance of upload uploadID
// at bucket and prefix vacated, keys, are left in place though no manifest of
// the upload names them now (#1858 review round 8). The pre-#1012 copy of its
// manifest, which named them, is removed, and storing the manifest again
// failed: what is stored now, if anything, is another command's manifest,
// built from one that didn't name them either. They are billed until deleted,
// so the warning lists those that are stored and no other upload names
// (vacatedChunksToDelete), and says when they can be deleted: once the
// upload's manifest, at upload, is settled. Not one outside own, the
// upload's own roots, nor one in, or beside, an upload root nested in them,
// which may be another upload's (#3010). It reads on
// pipeline.SettleContext, as the balance is failing.
func orphanedVacatedChunks(ctx context.Context, w io.Writer, s3Client *s3.Client, kmsClient *kms.Client,
	bucket, prefix, uploadID, upload string, own, keys []string) {
	sctx, cancel := pipeline.SettleContext(ctx)
	defer cancel()
	all, unreadable, lerr := listUploadManifestsChecked(sctx, s3Client, kmsClient, bucket, prefix)
	deletable, warning := vacatedChunksToDelete(w, keys, all, unreadable, lerr, uploadID, prefix)
	if warning != "" {
		_, _ = fmt.Fprintf(w, "Warning: %s\n", warning)
	}
	if present, _, perr := existingObjects(sctx, s3Client, bucket, prefix, deletable, nil); perr == nil {
		deletable = present.only(deletable)
	}
	deletable = keepVacatedOrSay(sctx, w, s3Client, bucket, prefix, own, deletable) // #3010
	_, _ = fmt.Fprintf(w, "Warning: left the %d vacated chunk(s) in place. No manifest of this upload names them now "+
		"that its pre-#1012 copy is removed, so they are billed until deleted. Once the upload's manifest is settled "+
		"(`cargoship verify %s --deep` passes), delete these %d, which no other upload names either:\n",
		len(keys), shellArg("s3://"+bucket+"/"+upload), len(deletable))
	for _, key := range deletable {
		_, _ = fmt.Fprintf(w, "  %s\n", vacatedItem(bucket, key)) // the #3079 review, round 3, 3
	}
}

// rebalancedManifestWriteFailed settles a balance whose write of the updated
// manifest failed with werr (#1781). Only that manifest names the chunks the
// rebalance wrote, newKeys, and S3 can store a write whose response, and every
// retry's, was lost, so the manifest at the upload's key is read back first:
//
//   - It is the manifest sent, sent, byte for byte: the write was stored.
//     It returns no error, and the balance goes on. src is its source, with
//     the ETag S3 gave it, so a restore of it is stored only if it is still
//     there (#1981 review, F1).
//   - It names any of the new chunks: the write was stored. Their keys are
//     this run's own (#1791 review), so no other manifest names one. When
//     it isn't the one sent, or names only some of them, another command,
//     such as another balance, has stored a manifest built on this run's
//     since (#1852 review, nit 4), and changed is true. stored is the
//     manifest as read back, which a restore stores again, and src its
//     source, with its ETag. It used to take a manifest that names only some
//     for a write that wasn't stored, and left the chunks this run vacated,
//     named by nothing.
//   - It can't be read: it may name them, so each stays, and the error lists
//     them.
//   - S3 refused every request of the write, or it was refused before any was
//     sent, or the manifest changed since this run read it
//     (manifest.ErrManifestChanged) (refused): nothing was stored, so the new
//     chunks the manifest as read back doesn't name are deleted
//     (pipeline.RemoveNewChunks). They used to be left, billed, with nothing
//     naming them. When the manifest changed, another balance, or another
//     writer, stored it, and the error says to run balance again; when it
//     was deleted, by a prune or a delete, that there is nothing to run
//     again (#1981 review round 3).
//   - Otherwise a request may have reached S3 and not been answered (a reset
//     connection, a timeout, a 5xx), and such a write can still be stored
//     after the read (#1791 review). The new chunks stay, and the error lists
//     them.
//
// The read and the deletes run on pipeline.SettleContext, so a balance
// interrupted at the write still settles (#1791 review).
func rebalancedManifestWriteFailed(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client,
	bucket, prefix, uploadID string, sent *manifest.SentObject, left rebalanceLeft, werr error,
	refused bool) (stored *manifest.Manifest, src manifest.ManifestSource, changed bool, err error) {
	newKeys := left.newKeys
	sctx, cancel := pipeline.SettleContext(ctx)
	defer cancel()
	ours, isOurs, serr := sent.Source(sctx, s3Client)
	if serr == nil && isOurs {
		return nil, ours, false, nil
	}
	stored, src, rerr := manifest.DownloadFromS3WithOptions(sctx, s3Client, kmsClient, bucket, prefix, uploadID,
		manifest.DownloadOptions{ETag: true})
	if rerr != nil && !manifest.IsNotFound(rerr) {
		return nil, src, false, left.kept(sctx, s3Client, kmsClient, bucket, prefix, werr, fmt.Sprintf("reading it "+
			"back failed (%v), so it may be stored and name them", rerr))
	}
	unnamed := newKeys
	if rerr == nil {
		unnamed = keysNotNamedBy(newKeys, []*manifest.Manifest{stored}, nil, prefix)
	}
	if len(unnamed) < len(newKeys) {
		// Another object is there (serr == nil), or one may be: a read of
		// what is there that failed tells nothing.
		return stored, src, len(unnamed) > 0 || serr == nil, nil
	}
	if !refused {
		return nil, src, false, left.kept(sctx, s3Client, kmsClient, bucket, prefix, werr, "S3 may have got the write "+
			"without answering, and such a write can still be stored after the manifest as read back, which doesn't "+
			"name them")
	}
	cause := fmt.Errorf("failed to upload manifest (no vacated chunk was deleted; the previous manifest is intact): %w", werr)
	switch {
	case errors.Is(werr, manifest.ErrManifestChanged) && manifest.IsNotFound(rerr):
		// #1981 review round 3: a prune removed the version, or a delete the
		// upload. It was told to run balance again, of an upload there is
		// no more.
		cause = fmt.Errorf("the manifest of %s was deleted while this balance ran: another command, such as prune or "+
			"delete, removed the upload, so this rebalance isn't stored, no vacated chunk was deleted, and there is "+
			"nothing to run balance on again: %w", uploadID, werr)
	case errors.Is(werr, manifest.ErrManifestChanged):
		cause = fmt.Errorf("another balance, or another writer, changed the manifest of %s while this balance ran, so "+
			"this rebalance isn't stored: the manifest is as that one left it, and no vacated chunk was deleted. "+
			"Run balance again to rebalance the upload as it is now: %w", uploadID, werr)
	}
	return nil, src, false, pipeline.RemoveNewChunks(ctx, s3Client, bucket, unnamed, cause)
}

// keptNewChunks is the error of a balance whose manifest write failed and
// that keeps the new chunks it wrote, left.newKeys, since the manifest may
// name them (why).
//
// #3160: it said to delete them if the upload's manifest named none of
// them. S3 can store the write after a read of the manifest that doesn't
// name them, and the manifest it stores then names what the delete
// removed. It says not to, and to run balance again, which rebalances the
// upload from the manifest that is stored then, whichever that is.
//
// The #3177 review, round 2: whichever it is, chunks are left that no
// manifest names, billed: the ones this run vacated, if S3 stores the
// write, as the run stopped before deleting them, or its new ones, if S3
// doesn't. It says both, with the count and bytes of each, from what the
// run wrote and planned, and the root they are under. Round 1 had the next
// balance delete them, which the review dropped: what may still be named,
// by a manifest a write in flight stores or a sync child that reuses a
// chunk, needs the fence #3112 gives, and a chunk left is only billed.
//
// Round 3, 1: a balance again is safe at once only when this write was
// conditional on the manifest this run read (left.conditional): S3 refuses
// it once that balance has stored its own. A plain one, as a store that gave
// no ETag for the read makes, can land after a balance again has stored its
// manifest and deleted the chunks it vacated, and names those. So then it
// says to wait first, until nothing under the manifest's root has been
// written for orphanQuietPeriod, when the write has landed or never will.
// Round 3, 2: the chunks it vacated are those the delete after a stored
// manifest would remove (settleVacated).
func keptNewChunks(werr error, bucket string, left rebalanceLeft, why string) error {
	urls := make([]string, len(left.newKeys))
	for i, key := range left.newKeys {
		urls[i] = "s3://" + bucket + "/" + key
	}
	again := "Run balance again to rebalance the upload from the manifest stored then: this write was " +
		"conditional on the manifest this run read, so S3 can't store it over the one a balance again stores"
	if !left.conditional {
		again = fmt.Sprintf("This write was a plain one, as S3 gave no ETag for the manifest this run read, so it "+
			"may still land and replace the manifest a balance again stores, which then names chunks that balance "+
			"deleted. Run balance again once nothing under %s has been written for %s, when the write has landed "+
			"or never will: it rebalances the upload from the manifest stored then",
			keyRoots(bucket, left.id, []string{left.manifestKey}), waitOf(orphanQuietPeriod))
	}
	return fmt.Errorf("failed to upload manifest (no vacated chunk was deleted): %w; %s, so the %d new chunk(s) the "+
		"rebalance wrote are kept: %s. Don't delete them: S3 may have stored this write, or may still store it, "+
		"and the manifest it stores names them. This balance deletes nothing, so what it leaves under %s that no "+
		"manifest names, billed, depends on the write: if S3 stores it, %s; if it doesn't, the %d new chunk(s) it "+
		"wrote (%d bytes). %s", werr, why, len(left.newKeys), strings.Join(urls, ", "), left.roots(bucket),
		left.vacated(), len(left.newKeys), left.newBytes, again)
}

// rebalanceLeft is what a balance of upload id, whose manifest write S3 may
// yet store, leaves that no manifest names (the #3177 review, round 2): the
// new chunks it wrote, if S3 doesn't store it, or the chunks it vacated, if
// it does, at the keys it read them at, with their bytes.
type rebalanceLeft struct {
	id                     string
	newKeys, vacatedKeys   []string
	newBytes, vacatedBytes int64
	// obsolete are the keys of the chunks the run vacated
	// (pipeline.RebalanceResult.ObsoleteChunkKeys), and own the upload's
	// own roots, from which settleVacated finds vacatedKeys. vacatedErr is
	// why it couldn't (the #3177 review, round 3, 2).
	obsolete, own []string
	vacatedErr    error
	// conditional is whether the write was conditional on the manifest the
	// run read (manifest.ManifestSource.GuardsWriteOf), and manifestKey the
	// key it stores (the #3177 review, round 3, 1).
	conditional bool
	manifestKey string
}

// leftByRebalance is what result, the rebalance of m, read under prefix,
// which m now records, leaves that no manifest names, whichever way its
// manifest write, on condition of src, the manifest the run read, goes: the
// new chunks it wrote, with the sizes m records of them. The chunks it
// vacated that are left if S3 stores the write are found as the error is
// made (settleVacated).
func leftByRebalance(m *manifest.Manifest, src manifest.ManifestSource, prefix string,
	result *pipeline.RebalanceResult) rebalanceLeft {
	left := rebalanceLeft{id: m.UploadID, newKeys: result.NewChunkKeys, obsolete: result.ObsoleteChunkKeys,
		own: balanceOwnRoots(prefix, m), conditional: src.GuardsWriteOf(m, false),
		manifestKey: manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ)}
	written := make(map[string]bool, len(result.NewChunkKeys))
	for _, key := range result.NewChunkKeys {
		written[key] = true
	}
	for _, c := range m.Chunks {
		if written[manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)] {
			left.newBytes += c.CompressedSize
		}
	}
	return left
}

// kept is keptNewChunks of l, once settleVacated has found what the chunks
// the run vacated leave, on ctx.
func (l rebalanceLeft) kept(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string,
	werr error, why string) error {
	l.settleVacated(ctx, s3Client, kmsClient, bucket, prefix)
	return keptNewChunks(werr, bucket, l, why)
}

// settleVacated finds, of l.obsolete, the chunks the run vacated, those the
// delete after a stored manifest would remove, with their sizes, as that
// delete finds them (the #3177 review, round 3, 2): it leaves out each that
// another upload names, such as a version a prune compacted
// (vacatedChunksToDelete), each key no object is at, and each outside the
// upload's own roots, l.own, or in, or beside, an upload root nested in them
// (keepVacated). A chunk read at its key before #1637 where another upload
// may store one is never among them (pipeline.RebalanceResult.KeptPriorKeys).
// Round 2 counted every chunk the run vacated, so one another version names
// was said to be named by none, and billed. When it can't tell, as a listing
// fails or a manifest can't be read, vacatedErr says why.
func (l *rebalanceLeft) settleVacated(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket,
	prefix string) {
	if len(l.obsolete) == 0 {
		return
	}
	all, unreadable, lerr := listUploadManifestsChecked(ctx, s3Client, kmsClient, bucket, prefix)
	deletable, warning := vacatedChunksToDelete(io.Discard, l.obsolete, all, unreadable, lerr, l.id, prefix)
	if lerr != nil || len(unreadable) > 0 {
		l.vacatedErr = errors.New(warning)
		return
	}
	present, _, err := existingObjects(ctx, s3Client, bucket, prefix, deletable, nil)
	if err != nil {
		l.vacatedErr = fmt.Errorf("couldn't list which of their keys hold an object: %w", err)
		return
	}
	rest, _, _, _, err := keepVacated(ctx, s3Client, bucket, prefix, l.own, present.only(deletable))
	if err != nil {
		l.vacatedErr = fmt.Errorf("unable to look for an upload stored inside this upload's root (%s): %w",
			nestedUploadsIssue, err)
		return
	}
	l.vacatedKeys, l.vacatedBytes = rest, present.total(rest)
}

// vacated says what of the chunks the run vacated is left, named by no
// manifest, if S3 stores the write.
func (l rebalanceLeft) vacated() string {
	switch {
	case l.vacatedErr != nil:
		return fmt.Sprintf("the chunks this run vacated that no other upload names, which this run can't tell: %v",
			l.vacatedErr)
	case len(l.vacatedKeys) > 0:
		return fmt.Sprintf("the %d chunk(s) this run vacated that no other upload names (%d bytes)",
			len(l.vacatedKeys), l.vacatedBytes)
	case len(l.obsolete) == 0:
		return "none, as this run vacated no chunk"
	}
	return "none: another upload names, or may own, each chunk this run vacated"
}

// roots names the roots, as s3:// URLs in bucket, that l's keys are under
// (keyRoots).
func (l rebalanceLeft) roots(bucket string) string {
	return keyRoots(bucket, l.id, append(append([]string(nil), l.newKeys...), l.vacatedKeys...))
}

// keyRoots names the roots, as s3:// URLs in bucket, that keys, of upload
// id, are under: each key's own, up to its uploads/<id>/. A rooted upload's
// chunks are under /p/uploads/<id>/, not p/uploads/<id>/, as a release
// before v0.44.0 stored them (manifest.IsRootedPrefix), and its new chunks
// under the root manifest.ResolveObjectKey gives m.Prefix, so the root
// named is the one the keys are at, each once.
func keyRoots(bucket, id string, keys []string) string {
	dir := "uploads/" + id + "/"
	var roots []string
	for _, key := range keys {
		i := strings.LastIndex(key, dir)
		if i < 0 {
			continue
		}
		if root := "s3://" + bucket + "/" + key[:i+len(dir)]; !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	if len(roots) == 0 {
		return "the upload"
	}
	return strings.Join(roots, " and ")
}

// vacatedChunksToDelete returns the chunk keys a rebalance of upload self
// vacated that no other manifest in all (read from readPrefix) names, which are
// safe to delete, and a warning when it keeps any (#1022). A version that prune
// compacted names its former ancestors' chunks by key, so deleting a chunk the
// rebalanced upload no longer needs could still remove data that version reads.
// all, unreadable and listErr are the listing of the prefix: when it failed, or
// a manifest could not be read, every vacated chunk stays. The warning is
// for w, with each upload ID as termsafe.LineFor writes it there (#3071).
func vacatedChunksToDelete(w io.Writer, keys []string, all []*manifest.Manifest, unreadable []unreadableManifest,
	listErr error, self, readPrefix string) (deletable []string, warning string) {
	switch {
	case listErr != nil:
		return nil, fmt.Sprintf("could not list the other uploads here (%v); left all %d vacated chunk(s) in place", listErr, len(keys))
	case len(unreadable) > 0:
		return nil, fmt.Sprintf("%d upload manifest(s) here could not be read (%s), so another upload may still read "+
			"the vacated chunks; left all %d in place", len(unreadable), unreadableSummaryFor(w, unreadable), len(keys))
	}
	holders := manifest.ReferencingUploads(keys, all, readPrefix, self)
	if len(holders) == 0 {
		return keys, ""
	}
	others := make([]*manifest.Manifest, 0, len(all))
	for _, m := range all {
		if m.UploadID != self {
			others = append(others, m)
		}
	}
	deletable = keysNotNamedBy(keys, others, nil, readPrefix)
	return deletable, fmt.Sprintf("upload(s) %s still read some vacated chunks (a compacted version, or one that "+
		"reuses this upload's data); left %d in place", linesFor(w, holders), len(keys)-len(deletable))
}

// dryRunStorage reports, for a --dry-run, the class --execute would write the
// new chunks in, or why it would refuse, and what deleting the chunks it
// vacates early would be billed (#1531). It reads the source chunks with
// HeadObject; when that fails it says so and the dry run goes on. The #2641
// review, round 4: --execute refuses a chunk it would move out of a KMS key
// (refuseMoveOutOfKMS), which kmsClient resolves an alias for. Round 5, B3:
// that refusal is returned, which the dry run says with its other
// refusals, exit 1, as the help says a dry run tells. Round 6, 3: so is the
// refusal of new chunks stored apart from storedAs, the manifest a trust
// flag let through (refuseSplitStorage). Round 8, 3: a check of theirs that
// fails, a HEAD, a read or a key it can't resolve, is an unknown class, as
// a HEAD of InspectSourceChunks that fails is, and the dry run goes on.
func dryRunStorage(ctx context.Context, out io.Writer, s3Client *s3.Client, kmsClient *kms.Client, bucket string,
	m *manifest.Manifest, plan *pipeline.RebalancePlan, storedAs *manifest.StoredSSE) error {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	sources, err := pipeline.InspectSourceChunks(ctx, s3Client, bucket, m, plan)
	switch {
	case errors.Is(err, context.Canceled):
		return err // the #2641 review, round 7, 2: the run's, not the chunks'
	case err != nil:
		p("Storage class:     unknown (%v)\n", err)
		return nil
	case len(sources) == 0:
		return nil // nothing moves
	}
	class, err := pipeline.RebalanceStorageClass(sources)
	var refused *pipeline.RefusalError
	switch {
	case errors.As(err, &refused):
		p("\n⚠️  --execute would refuse: %s\n", refused.Reason)
		return nil
	case err != nil:
		p("Storage class:     unknown (%v)\n", err)
		return nil
	}
	// The #2641 review, round 7, 2: only a refusal is what --execute would
	// refuse (keyRefusal), and the run's cancellation is returned as it is:
	// wrapped as a refusal, a Ctrl-C said --execute would be refused. Round
	// 8, 3: any other failure, a HEAD, the read of the bucket's default
	// (s3:GetEncryptionConfiguration) or kms:DescribeKey, which v0.54.0's dry
	// run never made, is an unknown storage class, as for a HEAD above, which
	// --execute would fail on: returned, it failed the dry run, exit 1,
	// before it said its refusals.
	keys := newKeyResolver(describerOf(kmsClient))
	var unknown error
	for _, check := range []struct {
		run    func() error
		refuse string
	}{
		{func() error { return refuseMoveOutOfKMS(ctx, s3Client, keys, bucket, m.UploadID, sources) },
			"to keep files under a KMS key"},
		{func() error { return refuseSplitStorage(ctx, s3Client, keys, bucket, m.UploadID, storedAs) },
			"to store the new chunks as the manifest is"},
	} {
		err := check.run()
		switch {
		case err == nil:
		case errors.As(err, new(keyRefusal)):
			p("Storage class:     --execute would refuse, %s (below)\n", check.refuse)
			return err
		case errors.Is(err, context.Canceled):
			return err
		case unknown == nil:
			unknown = err
		}
	}
	if unknown != nil {
		p("Storage class:     unknown, which --execute would fail on (%v)\n", unknown)
		return nil
	}
	p("Storage class:     %s (the new chunks keep the class of the chunks they come from)\n", class)
	ed := estimateEarlyDeletion(class, sources, time.Now())
	if ed.chunks > 0 {
		p("\n⚠️  %s\n", ed)
	}
	if c := ed.caveat(); c != "" {
		p("\n%s\n", c)
	}
	return nil
}

// balanceWouldRefuse is a dry run's finding that --execute would refuse
// (dryRunStorage), which the balance says with the run's other refusals,
// exit 1 (the #2641 review, round 5, B3): err, of how the chunks are stored,
// and encrypted, of an encrypted upload (#903, #2843), each nil for none.
type balanceWouldRefuse struct{ err, encrypted error }

// Error returns the refusals --execute would make.
func (e *balanceWouldRefuse) Error() string { return errors.Join(e.err, e.encrypted).Error() }

// Unwrap returns the refusals --execute would make.
func (e *balanceWouldRefuse) Unwrap() []error {
	return slices.DeleteFunc([]error{e.err, e.encrypted}, func(err error) bool { return err == nil })
}

// unlessStopped returns what confirm, printing on out, returns, or, once ctx
// is done first, an error saying so (#1994): confirm may wait on an answer
// nobody gives, and is left to it. Once ctx is done, what it prints is
// dropped, so it doesn't write on out as the run goes on to.
func unlessStopped(ctx context.Context, out io.Writer, confirm func(out io.Writer) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped at the question, before anything was written: %w", err)
	}
	w := &stoppableWriter{w: out}
	done := make(chan error, 1)
	go func() { done <- confirm(w) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		w.stop()
		return fmt.Errorf("stopped at the question, before anything was written: %w", ctx.Err())
	}
}

// stoppableWriter writes to w until stop is called, and drops what it is
// given after (unlessStopped).
type stoppableWriter struct {
	mu      sync.Mutex
	w       io.Writer
	stopped bool
}

// Write writes p to w, or drops it once the writer is stopped.
func (s *stoppableWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return len(p), nil
	}
	return s.w.Write(p)
}

// stop drops every later write, once any write under way is done.
func (s *stoppableWriter) stop() {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
}

// lateSignalWarning is the warning of a balance --execute of upload id that
// signal sig reached once its updated manifest was stored (#1994): the
// balance stands. That this run finished what followed is said only when it
// returned no error, err, and its grace context, grace, didn't run out
// (#2002 review, L2), as "the balance stands, and …" (#2038).
func lateSignalWarning(sig os.Signal, id string, err error, grace context.Context) string {
	what := ", and this run finished what followed first"
	if err != nil || grace.Err() != nil {
		what = "; see above for what followed"
	}
	return fmt.Sprintf("⚠️  %s arrived after the updated manifest of %s was stored; the balance stands%s",
		signalName(sig), id, what)
}

// balanceInterruptedError is a balance --execute that SIGINT or SIGTERM
// stopped before its updated manifest was stored (#1994). It unwraps to the
// *InterruptedError, so it exits 130 or 143, and to cause, what the run's
// stop left: the new chunks it deleted, or those it kept, named.
type balanceInterruptedError struct {
	*InterruptedError
	stage string // when the signal stopped it
	cause error
}

// Error names the upload, the signal and when it stopped the run, then what
// that left.
func (e *balanceInterruptedError) Error() string {
	return fmt.Sprintf("balance of %s interrupted by %s %s: %v", e.UploadID, signalName(e.Signal), e.stage, e.cause)
}

// Unwrap returns the *InterruptedError and the cause.
func (e *balanceInterruptedError) Unwrap() []error { return []error{e.InterruptedError, e.cause} }

// movedNothing reports whether result, a balance --execute's, moved no file
// and wrote and vacated no chunk, as when the shards were already balanced,
// so the manifest it read is the one it would store (#2542).
func movedNothing(result *pipeline.RebalanceResult) bool {
	return result.FilesReassigned == 0 && len(result.NewChunkKeys) == 0 && len(result.ObsoleteChunkKeys) == 0
}

// interruptedBalance is the error of a balance --execute of upload id whose
// RebalanceShards, which wrote result's new chunks (result is nil when it
// wrote none), failed with err once sig stopped it (#1994). The manifest
// isn't written before RebalanceShards returns, so it is as it was, and the
// new chunks are deleted, or named in err.
func interruptedBalance(sig os.Signal, id string, result *pipeline.RebalanceResult, err error) error {
	stage := "before its updated manifest was stored, so the manifest is as it was"
	if result == nil || len(result.NewChunkKeys) == 0 {
		stage = "before it wrote anything, so the upload is as it was"
	}
	return &balanceInterruptedError{InterruptedError: &InterruptedError{Signal: sig, UploadID: id}, stage: stage, cause: err}
}

// confirmRebalance is balance --execute's RebalanceConfig.Confirm: it says
// which class the new chunks are written in and, when the chunks the rebalance
// vacates are younger than their class's minimum storage duration, what
// deleting them is billed, and asks on in before anything is written (#1531).
// yes (--yes) skips the question. With no terminal to ask on it refuses.
func confirmRebalance(in io.Reader, out io.Writer, class types.StorageClass, sources []pipeline.SourceChunk, yes bool, now time.Time) error {
	if len(sources) == 0 {
		return nil // nothing moves
	}
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(out, format, a...) }
	p("\n📦 Writing the new chunks in %s, the class of the chunks they come from\n", class)
	ed := estimateEarlyDeletion(class, sources, now)
	if c := ed.caveat(); c != "" {
		p("\n%s\n", c)
	}
	if ed.chunks == 0 {
		return nil
	}
	p("\n⚠️  %s\n", ed)
	if yes {
		return nil
	}
	if !isInteractive(in) {
		return fmt.Errorf("%w: balance --execute would delete %d %s chunk(s) before the %d-day minimum storage duration, "+
			"which S3 bills as an early deletion, and there is no terminal to confirm that on: pass --yes to accept",
			ErrUsage, ed.chunks, class, ed.minDays)
	}
	p("\nProceed with the rebalance? [y/N]: ")
	line, _ := bufio.NewReader(in).ReadString('\n') // no answer reads as "no"
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return fmt.Errorf("balance --execute cancelled by user; nothing was written (use --yes to skip this prompt)")
}

// earlyDeletion is what S3 bills for deleting the chunks a rebalance vacates
// before their class's minimum storage duration: the storage of the days
// remaining (#1531).
type earlyDeletion struct {
	class   types.StorageClass
	minDays int     // the class's minimum storage duration
	chunks  int     // vacated chunks younger than minDays
	usd     float64 // their remaining days' storage, at the table's price
	older   int     // vacated chunks written more than minDays ago
}

// estimateEarlyDeletion prices deleting the Vacated chunks of sources, all in
// class, at now: each is billed for the minimum storage duration's remaining
// days, at least the class's minimum billable size, at pricingfallback's
// us-east-1 list price. A chunk's age is counted from its LastModified.
func estimateEarlyDeletion(class types.StorageClass, sources []pipeline.SourceChunk, now time.Time) earlyDeletion {
	ed := earlyDeletion{class: class, minDays: minStorageDays(class)}
	if ed.minDays == 0 {
		return ed
	}
	price := pricingfallback.StoragePrice(cargoconfig.StorageClass(class))
	minBytes := pricingfallback.MinBillableObjectBytes(cargoconfig.StorageClass(class))
	for _, c := range sources {
		if !c.Vacated {
			continue
		}
		remaining := float64(ed.minDays) - now.Sub(c.LastModified).Hours()/24
		if remaining <= 0 {
			ed.older++
			continue
		}
		ed.chunks++
		ed.usd += float64(max(c.Size, minBytes)) / (1 << 30) * price * remaining / 30
	}
	return ed
}

// caveat is the note for vacated chunks written longer ago than the minimum,
// or "": a lifecycle rule that moved a chunk into its class restarted the
// count, and S3 doesn't report when, so they may be billed too.
func (ed earlyDeletion) caveat() string {
	if ed.older == 0 {
		return ""
	}
	return fmt.Sprintf("ℹ️  This rebalance deletes %d %s chunk(s) written more than %d days ago. If a lifecycle rule moved "+
		"them into %s, the minimum storage duration counts from that move, which S3 doesn't report, and deleting "+
		"them within %d days of it is billed as an early deletion.", ed.older, ed.class, ed.minDays, ed.class, ed.minDays)
}

// String is the warning: "This rebalance deletes 2 STANDARD_IA chunk(s) ...".
func (ed earlyDeletion) String() string {
	cost := fmt.Sprintf("about $%.2f", ed.usd)
	if ed.usd < 0.005 {
		cost = "under $0.01"
	}
	return fmt.Sprintf("This rebalance deletes %d %s chunk(s) younger than %s's %d-day minimum storage duration.\n"+
		"   S3 bills that as an early deletion, for the days remaining: %s at the us-east-1 list price.",
		ed.chunks, ed.class, ed.class, ed.minDays, cost)
}

// minStorageDays returns class's minimum storage duration in days, or 0 for a
// class that has none.
func minStorageDays(class types.StorageClass) int {
	switch class {
	case types.StorageClassStandardIa:
		return costs.MinStorageDurationStandardIA
	case types.StorageClassOnezoneIa:
		return costs.MinStorageDurationOneZoneIA
	case types.StorageClassGlacierIr:
		return costs.MinStorageDurationGlacierIR
	case types.StorageClassGlacier:
		return costs.MinStorageDurationGlacier
	case types.StorageClassDeepArchive:
		return costs.MinStorageDurationDeepArchive
	}
	return 0
}

// parseBalanceS3URL parses an S3 URL into bucket and prefix
func parseBalanceS3URL(s3URL string) (bucket, prefix string, err error) {
	if len(s3URL) < 5 || s3URL[:5] != "s3://" {
		return "", "", fmt.Errorf("URL must start with s3://")
	}

	path := s3URL[5:]
	slashIdx := -1
	for i, c := range path {
		if c == '/' {
			slashIdx = i
			break
		}
	}

	if slashIdx == -1 {
		return path, "", nil
	}

	bucket = path[:slashIdx]
	prefix = path[slashIdx+1:]

	// #1118: without leading or trailing slashes. Only one trailing slash
	// used to be removed.
	return bucket, manifest.NormalizePrefix(prefix), nil
}

// extractUploadID extracts upload ID and base prefix from a full path
// Input:  "data/uploads/20261201-a1b2c3d4e5f60718"
// Output: "20261201-a1b2c3d4e5f60718", "data"
//
// It is parseUploadPath, the rule every other command uses: balance had its own
// split at the first "/uploads/", which misread a prefix with an "uploads"
// segment of its own (#1340).
func extractUploadID(fullPath string) (uploadID, prefix string, err error) {
	prefix, uploadID, err = parseUploadPath(fullPath)
	return uploadID, prefix, err
}

// outputBalanceJSON outputs balance analysis in JSON format
func outputBalanceJSON(balance *pipeline.ShardBalance) error {
	encoder := json.NewEncoder(termsafe.Stdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(balance)
}
