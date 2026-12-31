package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// NewDeleteCmd creates the 'delete' command for removing uploads
func NewDeleteCmd() *cobra.Command {
	var (
		bucket   string
		prefix   string
		uploadID string
		region   string
		yes      bool
		force    bool // deprecated alias for yes (#1026)
		dryRun   bool

		allowDependents bool
		allowUnreadable bool
		allowRelocated  bool
		// acceptUnresolved is --accept-unresolved (#2432).
		acceptUnresolved bool
		allowDropping    bool // #1891
		// trustPlaintext and trustKeys are --trust-plaintext-manifest and
		// --trust-manifest-key, which the judgment of the manifest delete
		// reads takes, as a read's does (#2653).
		trustPlaintext bool
		trustKeys      manifestKeys
		// allowOutside is --allow-outside-objects (#2653).
		allowOutside bool
		// allowNested is --allow-nested-uploads (#2877).
		allowNested bool
		// allowUndated is --allow-undated-replacement (#3053).
		allowUndated bool
	)

	cmd := &cobra.Command{
		Use:   "delete [s3://bucket/prefix/uploads/upload-id]",
		Short: "Delete a CargoShip upload from S3",
		Args:  cobra.MaximumNArgs(1),
		Long: `Delete a complete CargoShip upload including all chunks, shards, and manifest.

The delete command removes an entire upload from S3:
1. Downloads manifest to identify all S3 objects
2. Lists them, so it counts and deletes only the objects that exist
3. Aborts the multipart uploads left open under its uploads/<id>/ by a run
   that stopped while storing a chunk, whose parts S3 bills until then
4. Deletes its data objects: the chunk archives across all shards, or a
   direct upload's one object per file, from its own uploads/<id>/ (and,
   for a version prune compacted, its chunks and files in those of the
   versions it merged, which hold no manifest now)
5. Deletes every other object under the upload's own uploads/<id>/ that the
   manifest doesn't name (a partial manifest, chunks of an interrupted run),
   except one another upload's manifest names: that is kept, and reported
6. Deletes the manifest file
7. Shows summary of deleted objects and the space freed

When a budget store exists, what S3 confirms it deleted closes the upload's
entries in the accrual ledger, and those of any upload whose objects its
manifest names, booking the rest of a storage class's minimum storage
duration for data deleted before it ends. What is still stored after the
delete, by a listing made then, stays open. If that early deletion takes or
keeps a cost budget over its limit, delete warns; it doesn't refuse.

A multipart upload there that received a part in the last 15 minutes is a
run still storing a chunk, so delete refuses until none has. If S3 refuses to
abort one, delete stops before deleting anything, so the upload is as it was,
and exits 1.

An interrupted upload, which has no final manifest, only the partial manifest
its run saved, is deleted the same way from its partial manifest, which goes
last. Since a running upload saves that partial manifest every 30 seconds,
delete refuses one saved less than 5 minutes ago: the upload may still be
running. It also refuses while anything else under uploads/<id>/ was written
in the last 5 minutes, since a running upload whose partial manifest can't be
saved shows only by the chunks it stores. A direct one that a release from
v0.31.0 to v0.51.1 stored to a prefix with a // or a . or .. segment
(s3://BUCKET/X//Y) has its files under that prefix with them collapsed,
X/Y/uploads/<id>/ (in its files/ from v0.44.0). They go with it, as a
completed upload's do, and so do the files its run stored in that files/
after it last saved the partial manifest, by the rule a resume deletes those
by: none in an upload root that holds an upload's manifest. A multipart
upload a stopped run left open there is aborted with it only when it is where
the files are (in that files/, or, as its manifest records them before
v0.44.0, directly under X/Y/uploads/<id>/), in no upload root that holds an
upload's manifest or that is below the upload's own; the plan names any
other, Not aborted, and leaves it open. A file there written in the last 5
minutes, or a multipart upload there that received a part in the last 15,
refuses the delete too
(https://github.com/scttfrdmn/cargoship/issues/2568).

An interrupted upload whose partial manifest can't be read (it is corrupt, or
under a KMS key you can't use) is refused, since that manifest says what the
upload stored. If the upload is abandoned, --allow-unreadable deletes it
anyway: every object under its uploads/<id>/, the partial manifest last,
except one another upload's manifest names. Delete takes only the objects
there from a readable partial manifest too, so nothing is missed. The other
checks still apply. One whose partial manifest records another upload ID was
copied or moved here; --allow-relocated deletes only the objects under its
own uploads/<id>/. Such a copy whose partial manifest also records the
prefix it is read under with a leading slash is refused, as its keys name
the original's objects under /PREFIX/uploads/<id>/
(https://github.com/scttfrdmn/cargoship/issues/2514).

A run that stopped before it saved any manifest (a sync that was interrupted
or crashed, a failed ghostship cycle) leaves only its objects under
uploads/<id>/. Delete finds them by
listing that prefix, and refuses while anything there was written in the
last 15 minutes.

WARNING: This operation is IRREVERSIBLE. All data will be permanently deleted.

Anyone who may PutObject under the prefix may have written the manifest, so
delete judges it as a read does before it plans anything, and refuses (exit
1, in a dry run too) one a read doesn't trust: a plaintext manifest of data
stored under a KMS key that isn't stored under that key, or one sealed under
another key than its data's or its parent's. --trust-plaintext-manifest and
--trust-manifest-key accept one, as for restore. --trust-plaintext-manifest
also accepts a manifest read from its encrypted object whose content records
no manifest encryption, which CargoShip never seals: delete is the way to
remove such a plant, and takes only its own roots' objects without
--allow-outside-objects. A version whose parent isn't stored, or that links
into another dataset, is judged on its own, with a warning; one whose chain
can't be read for any other reason, as a corrupt parent or one under a KMS
key that can't be used, is refused, unless --allow-unreadable, which judges
it on its own too, with a warning. Otherwise fix the read and retry.

It refuses too (exit 1, in a dry run too, and deletes nothing, its manifest
neither) when the manifest names a data object outside the upload's own
uploads/<id>/ (current and pre-#1012, under /PREFIX/ for one held rooted,
and under the prefix with // or . or .. collapsed, as above), and names
each. CargoShip has stored every upload's objects there since v0.31.0, and a
manifest planted under the prefix can name any object of the bucket
(https://github.com/scttfrdmn/cargoship/issues/2653). A direct upload before
v0.31.0 stored each file at PREFIX/<path>: once you have checked that the
manifest is genuine, --allow-outside-objects deletes them with the upload.
The flag also deletes an object at the key a balance --execute from v0.42.0
until #1637 stored a chunk at, in a bucket named "uploads", outside every
upload root of the prefix, which delete refuses when it would delete the
object there: a manifest planted under the prefix places that key by the
prefix and bucket it records. An object the manifest names, at its key or
at such a key, in an upload root, uploads/<id>/, other than this upload's
and outside the prefix's own uploads/ trees, that holds no manifest, delete
never deletes, whatever the flags, refuses nothing over, and lists as Not
deleted, with its root (https://github.com/scttfrdmn/cargoship/issues/2781):
it may be another dataset's data, as a version prune compacted still reads
its ancestors' chunks in their roots once their manifests are gone, and a
manifest planted under a prefix that ends in /uploads names that of the
dataset one level up. Any key with uploads/<segment>/ in it, whatever the
segment, is in such a root, so a chunk such a balance under the prefix
"uploads" stored is kept too. They are kept: check who wrote the manifest,
and that no dataset at the root reads them, before you remove them by hand.
One object
outside them is taken without it: a chunk or file a version
prune compacted names in the uploads/<id>/ of a version prune deleted, which
holds no manifest under any spelling of the prefix, and where nothing was
written in the last 15 minutes and no multipart upload received a part in
them. Otherwise a run may still be storing it before its first manifest, and
delete refuses whatever the flags: run it again later. A file of an upload
a prune before v0.52.0 merged into this version, which that upload stored
under the prefix with its // or . or .. collapsed, refuses nothing: delete
never deletes one, whatever the flags, and lists it as Kept. An object in the
uploads/<id>/ of another upload whose manifest is stored there is that
upload's, as a file under x/y/uploads/<id>/ is under x//y when that upload's
manifest is under x//y/uploads/<id>/. When a manifest here other than this
upload's names it, delete leaves it in place, lists it as Not deleted, and
deletes the rest. One no other manifest names refuses the delete, and
--allow-outside-objects leaves it in place. These checks run again just
before deleting.

It refuses too (exit 1, in a dry run too, and deletes nothing) when an
object it would delete, or a multipart upload it would abort, is in an
upload root nested in its own, uploads/<id>/ below its uploads/<id>/ (or
below its root under /PREFIX/, for one held rooted), or beside one: under
the prefix the upload there was stored under, where a direct upload before
v0.31.0 stored its files, unless that prefix is this upload's own root.
The root and that prefix are matched with their // or . or .. collapsed
too, as a direct upload before v0.52.0 stored its files there. Such a root
is marked by what CargoShip writes in an upload's root: an object directly
in it whose name starts with "manifest." (a manifest, gzipped, encrypted or
partial, or a backup), a chunk under one of its shard- directories, a file
under its files/, as a direct upload stores before it saves its first
manifest (unless the root is in this upload's own files/ and its manifest,
final or partial, names the file), or a multipart upload. Another
upload may be stored there, as one whose prefix is inside this upload's
root is, and a release before v0.56.0 deleted it with this one, its
manifest too (https://github.com/scttfrdmn/cargoship/issues/2877). The
refusal names each such root, the first 10, with the commands that check
what it holds. cargoship list reads only a final manifest, so a root it
can't read may still hold an upload that is still running, or was
interrupted; aws s3 ls --recursive lists the objects there and when each
was written, but no multipart upload that hasn't completed, which aws s3api
list-multipart-uploads lists. If anything is recent, wait before
--allow-nested-uploads, and check again. A direct upload of a tree that holds such a file
itself, as a web site's uploads/x/manifest.json, is refused too: the
refusal names each such file its manifest names, and says how to tell
whether this upload wrote it (aws s3api head-object, or CloudTrail). So is
an interrupted direct upload of a tree that holds uploads/x/files/, when it
stored a file there after its last partial manifest, which doesn't name it:
nothing tells that file from another upload's, and the refusal says it may
be this upload's own, and how to tell.
--allow-nested-uploads deletes them as v0.55.0 did, and names each such
root once it is done. The budget entries of an upload stored there close
with what was deleted only in a budget store here that records them at
that location; one in another store, such as another machine's, stays open
until budget reconcile runs with that store. It looks again just before
deleting, in each such root an object it deletes is in, and at the
multipart uploads it aborts.

Before deleting, it refuses if the upload is still needed: if a newer
version chains through it or another upload names its objects (a compacted
version, or one that reuses its data), or if a manifest under the prefix can't
be read, so a dependent can't be ruled out. An interrupted upload counts by
its partial manifest, since resume would finish it on those objects; resume
it, or delete it, first. It checks again just before
deleting, after the confirmation prompt. If the uploads under the prefix
can't be listed at all, it refuses outright.

It also refuses, its dry run too (exit 1), a version holding a file that a
balance of a release from v0.31.0 to v0.51.1 moved and that verify --deep
fails, as MISBALANCED or UNRESOLVED (#1940): deleting it deletes the chunks
a repair or a check of the file reads. It checks those files as verify
--deep does, and so costs requests only for a version that has them: GETs
of chunk data, in a dry run too, can cost retrieval fees (STANDARD_IA,
GLACIER_IR). Restore any archived chunk the check names first. Then repair
the version with balance --repair, or accept its files with balance
--repair --execute --accept-unresolved. It refuses a version holding a file
whose order can't be told (ORDER UNKNOWN) too, unless --accept-unresolved
(#2432). A version that depends on it, as --allow-dependents leaves one, is
checked as well, of the files a balance of it moved. A copy, which balance
--repair refuses (another bucket, prefix or upload ID), is checked, but
warns only; an interrupted upload, or one that saved no manifest, isn't
checked. A check that can't run refuses the delete. A release before
v0.54.0 doesn't check.

A version that is the last of its dataset to hold some files takes them out
of the backup: files no other version of the dataset holds, and no version
recorded deleted, as when a later full version (sync --force) left out the
files deleted locally. A version that chains through it, which
--allow-dependents leaves unrestorable, holds none of them after the delete.
Delete names them, in a dry run too. When every other
version records that its sync doesn't track deletes, the dataset promises
that a file deleted from the source stays in the backup, so the delete is
refused, as dataset prune refuses the same loss, and checked again after the
prompt; --allow-dropping-files deletes it anyway. --allow-dependents doesn't
override this refusal: with it, a delete also needs --allow-dropping-files when
the dataset's syncs don't track deletes, since the dependents it leaves
unrestorable keep none of the files. A version written before v0.52.0 records
neither, so it only warns.

A full version (sync --force, or a fleet cycle's after its cache expired)
that records it replaced the upload counts, for restore --as-of, browse
--as-of and dataset diff with a date, from no earlier than the upload
(#2886), and so does one that replaced a version built on it, which
--allow-dependents leaves. When the delete would lower that time, as when a
writer whose clock was behind recorded the version, delete stores its
manifest again recording the time it counted from (not_before), after every
check and before it deletes anything, as dataset prune does for a version it
keeps (#3005, #3053); without it, a date before the upload would take such a
version once the upload is gone. The summary names each such version, in a
dry run too. A stamp that only the check after the prompt finds, or finds at
another time, refuses the delete before anything is written, with
--allow-undated-replacement too: run it again. Delete refuses (exit 1, in a
dry run too) when it can't store one: a manifest that is encrypted
(--encrypt-manifest), one at a key a release before v0.44.0 wrote, or one
another command stored again since it was read; and a write S3 refuses stops
the delete before anything is deleted. --allow-undated-replacement deletes
it anyway, leaving each such version counted from its own time, which it
names on stderr. When a write fails after the prompt, a version after it
that then needs a time the summary didn't show, or a time other than the one
it showed, is left so too and named, and the delete goes on: delete writes
nothing the summary didn't show. Object Lock doesn't stop the write, as it
doesn't stop dataset prune. A release before v0.57.0 doesn't store it.

An upload under a fleet writer's prefix, [BASE/]writers/<id>/, may be the
version that writer builds on. When the writer's heartbeat there checked in
within the last 2h (fleet monitor's default threshold), or within twice its
cycle when its heartbeat reports a longer one, and names the upload as the
newest version of a source, delete warns, in a dry run too, and names the
writer. Stop the writer before deleting it.

The upload is named by its S3 URL, as upload prints it, or by --bucket,
--prefix and --upload-id. A flag given with the URL must agree with it.

An upload copied or moved here, whose manifest records another prefix or
another upload ID, is refused unless --allow-relocated is given. With it, only
the copy's own objects are deleted, never the original's.

An upload whose manifest records a prefix with a leading slash, as a release
before v0.44.0 recorded one for s3://BUCKET//PREFIX and create upload before
v0.45.0 for --prefix /PREFIX, can have objects under /PREFIX/uploads/<id>/,
and such a release stored its manifest there too. Delete reads it there, and
deletes it whole: what it holds under /PREFIX/uploads/<id>/, the objects
there its manifest doesn't name among them, and, when PREFIX has a // or a
. or .. segment, the direct files such a release stored under that prefix
with them collapsed (/X/Y/uploads/<id>/ for /X//Y). The objects there the
manifest doesn't name are named and kept, as that root is also where an
upload to /X/Y was stored. It refuses, in a dry run too, and deletes
nothing, when the listing of /PREFIX/uploads/<id>/ fails, when a final
manifest of the upload is stored both there and under PREFIX/uploads/<id>/,
as a copy of one is, and for a PREFIX such as /X/.., whose files are under
/uploads/<id>/, where nothing tells them from a bucket-root upload's
(https://github.com/scttfrdmn/cargoship/issues/2141). Its check of the
uploads that depend on the one it deletes lists /PREFIX/uploads/ too, for
those such a release stored there: when that upload, or one under
PREFIX/uploads/, records such a prefix, and when that upload, or one under
PREFIX/uploads/ that depends on it, records a manifest format before 2.3,
which every release before v0.51.0 wrote. A listing there that fails
refuses the delete: allow s3:ListBucket on /PREFIX/uploads/. An upload with
no manifest that has objects under /PREFIX/uploads/<id>/, however PREFIX is
spelled, is refused. A multipart upload that such a release's run left open
under /PREFIX/uploads/<id>/ when it stopped while storing a chunk is aborted
with the upload, for one with no manifest and for one whose manifest records
such a prefix, and one still receiving parts refuses the delete, as under
PREFIX/uploads/<id>/ (https://github.com/scttfrdmn/cargoship/issues/2484).
A stale one under /X/Y/uploads/<id>/, which is also where an upload to /X/Y
was stored, is aborted only by the rule one under X/Y/uploads/<id>/ is: the
plan names any other, Not aborted, and leaves it open.
Listing its parts and aborting it take s3:ListMultipartUploadParts and
s3:AbortMultipartUpload on arn:aws:s3:::BUCKET//PREFIX/uploads/<id>/*, which
a grant on BUCKET/PREFIX/* doesn't cover; a refusal of either refuses the
delete, and deletes nothing. If S3 refuses the listing of the objects, or of
the multipart uploads, under /PREFIX/uploads/<id>/ of an upload with no
manifest, the delete is refused when a version under PREFIX/uploads/ records
such a prefix or format, or when the upload's ID may be one a release before
v0.51.0 made (8 hex digits after its date, where each release since makes
16), as only such a release began an upload that stored anything there.
Otherwise the plan notes where it couldn't look (Rooted roots:), and the
delete goes on, as before. The ID can't tell an upload a release before
v0.51.0 began under an ID given by hand in the shape since (create upload
--resume --upload-id with no saved progress started a fresh one under it):
such an upload is deleted as before, unless a version or its partial
manifest says otherwise. Any other failure of that listing refuses it. An
interrupted upload, or one with no manifest, is refused on the same terms
when S3 refuses delete's read of a final manifest of it under
/PREFIX/uploads/<id>/ and the listing there, as S3 refuses a role whose
s3:GetObject covers only PREFIX/* and whose s3:ListBucket covers only the
prefix PREFIX/; an interrupted upload's own partial manifest counts among
the versions. A release before v0.44.0 stored a completed upload's manifest
there, and a resume of it until v0.51.1 may have left objects under
PREFIX/uploads/<id>/. Allow s3:GetObject on
arn:aws:s3:::BUCKET//PREFIX/uploads/* and s3:ListBucket on the prefix
/PREFIX/uploads/<id>/, and run delete again, as a dry run first:
'Will delete upload: <id>' means it read the upload's final manifest
there, so the upload is complete, and a version built on it may be there
too; don't delete it unless you mean to remove that completed upload. Only
'Will delete interrupted upload:' or 'Will delete upload with no manifest:'
is of one that didn't complete. No flag overrides the refusal
(https://github.com/scttfrdmn/cargoship/issues/2988). Each line of the plan
that says what the delete leaves unlisted, unlooked at, undeleted or open
(Not listed:, Not looked at:, Not deleted:, Not aborted:) is marked ⚠️, as
is each Kept: line of what may be the upload's; a Kept: line of what other
uploads name isn't.

Use --dry-run to preview what would be deleted without actually deleting.
Use --yes to skip the confirmation prompt (for automation). It overrides none
of the checks: --allow-dependents and --allow-unreadable each override one,
and make whatever depends on the upload unrestorable. --force is a deprecated
alias for --yes.

Examples:
  # Delete an upload (with confirmation)
  cargoship delete s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718

  # Using flags
  cargoship delete --bucket my-bucket --prefix cargoship --upload-id 20261201-a1b2c3d4e5f60718

  # Dry run to see what would be deleted
  cargoship delete s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --dry-run

  # Delete without the confirmation prompt (automation); still refused if
  # anything depends on the upload
  cargoship delete s3://my-bucket/cargoship/uploads/20261201-a1b2c3d4e5f60718 --yes
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// #994: the URL form upload prints, or the flags.
			if err := resolveUploadTarget(args, &bucket, &prefix, &uploadID); err != nil {
				return err
			}
			// #1026: --force used to skip the prompt AND every guard. It now
			// means --yes only; overriding a guard takes its own flag.
			if force {
				yes = true
			}
			overrides := guardOverrides{dependents: allowDependents, unreadable: allowUnreadable}

			// Load AWS config
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			s3Client := newS3Client(cfg)
			kmsClient := newKMSClient(cfg, s3Client, bucket)

			// Download manifest (decryption-aware: handles --encrypt-manifest uploads,
			// #479 — a delete that can't read the manifest would orphan objects).
			termsafe.Printf("📥 Loading manifest: s3://%s/%s/uploads/%s/\n", bucket, prefix, uploadID)
			// #1426: a copy to another upload ID records the original's ID,
			// and its keys name the original's objects: deleting it removed
			// them. It is refused here unless --allow-relocated, which re-roots
			// its keys at this upload.
			// #2141: and where a release before v0.44.0 stored an upload to
			// s3://b//p, under /p/uploads/<id>/, which it deletes now.
			m, src, err := readUploadManifest(ctx, s3Client, kmsClient, bucket, prefix, uploadID,
				manifest.DownloadOptions{AllowRelocated: allowRelocated, RootedLocation: true})
			read := err // #2549: the manifest read's, for the rooted probe of an upload with no manifest
			// #1534: an interrupted upload has no final manifest, only the
			// partial one its run saved. Delete read the final one only, so it
			// failed for exactly the uploads the resuming guide says to delete.
			var interrupted *uploadManifestState
			var unreadRooted string          // #2511 review 2, N-d: said again beside the result
			var unseen *unseenRootedManifest // #2988 review, round 3: judged once the guard read the versions
			if manifest.IsNotFound(err) {
				var st uploadManifestState
				st, m, err = loadInterruptedUpload(ctx, s3Client, kmsClient, bucket, prefix, uploadID, allowRelocated,
					allowUnreadable, err)
				if err == nil { // #2988 review, round 3: unless its final manifest is under the rooted root
					unseen, err = probeUnseenRootedManifest(ctx, s3Client, bucket, prefix, uploadID, read)
				}
				if err == nil {
					interrupted = &st
					if st.unreadable != nil { // #1714
						termsafe.Printf("   No final manifest: upload %s was interrupted, and its partial manifest can't be read (%v); "+
							"--allow-unreadable is set, so every object under its uploads/%s/ is deleted\n", uploadID, st.unreadable, uploadID)
						// #2511 review, N4: nor does it say whether it
						// records "/p", so the rooted root isn't looked at.
						// #2545: nor whether it was one to s3://b//p/.
						if roots := rootedOwnRoots(prefix, uploadID); len(roots) > 0 {
							unreadRooted = fmt.Sprintf("⚠️ Not looked at:    s3://%s/%s, where %s, and s3://%s/%s, where %s: "+
								"the partial manifest that would say whether this upload was one can't be read, so what is "+
								"there, objects and multipart uploads, isn't deleted or aborted\n", bucket, roots[0],
								rootedStoredAt(bucket, prefix, roots[0]), bucket, roots[1],
								rootedStoredAt(bucket, prefix, roots[1]))
							termsafe.Print(unreadRooted)
						}
					} else {
						termsafe.Printf("   No final manifest: upload %s was interrupted, so its partial manifest is read instead\n", uploadID)
					}
				}
			}
			// #1563: a run that stopped before it saved a manifest of any
			// kind (a sync that failed or was interrupted, an upload that
			// crashed) leaves only its objects. They are found by listing.
			var orphan *orphanState
			var looked orphanState // #2484: what the listing found, for notStoredError too
			if manifest.IsNotFound(err) {
				looked, m, err = loadOrphanUpload(ctx, s3Client, bucket, prefix, uploadID, err)
				if err == nil { // #2988 review, round 3: unless its final manifest is under the rooted root
					unseen, err = probeUnseenRootedManifest(ctx, s3Client, bucket, prefix, uploadID, read)
				}
				if err == nil {
					orphan = &looked
				}
			}
			// #2331: nothing is stored under the ID, and the error says so,
			// wrapping the read's once. It said "failed to download manifest
			// from S3: failed to download manifest from S3: … NoSuchKey".
			if manifest.IsNotFound(err) {
				return notStoredError(ctx, s3Client, bucket, prefix, uploadID, looked.rootedOpen, err)
			}
			if errors.As(err, new(refusedLoad)) {
				return err
			}
			if err != nil {
				return fmt.Errorf("failed to download manifest from S3: %w", err)
			}
			termsafe.Print(rootedNote(uploadID, src)) // #2132
			// #2141 (#2139 review M1, L1): a manifest that records the prefix
			// "/p" can have objects under /p/uploads/<id>/, which this delete
			// lists and deletes too. Review of 7f3f385a, M1: one moved to the
			// current layout is deleted as before, so this runs before any
			// of its keys are built.
			// #2472 review, I1: an upload with no manifest records no
			// prefix, so its rooted roots are looked at from the prefix
			// given, however it is spelled.
			var rooted *rootedDelete
			var orphanProbe *rootedOrphanProbe
			if orphan != nil {
				orphanProbe, err = probeRootedOrphan(ctx, s3Client, bucket, prefix, uploadID, orphan.rootedOpen, read)
			} else {
				rooted, err = planRootedDelete(ctx, s3Client, m, bucket, prefix, uploadID)
			}
			if err != nil {
				return err
			}
			if orphan != nil {
				// #2549 (#2529 review 3, N3): said once the probe of its
				// rooted roots found no manifest there, which it refuses.
				termsafe.Printf("   No manifest: upload %s saved none, so its objects are found by listing uploads/%s/\n", uploadID, uploadID)
			}
			// #1616: a run that stopped while storing a chunk left its
			// multipart upload open under uploads/<id>/, and S3 bills its
			// parts until it is aborted. listOrphanState listed them already.
			// #2484: and under the rooted roots of one that records "/p"
			// (rootedMultipartRoots).
			// #2511 review, N1, I3: and the messages say where each is.
			mpuRooted, mpuSkipped := rootedMultipartRoots(rooted, m, prefix, uploadID)
			if orphan != nil {
				mpuRooted, mpuSkipped = orphanMultipartRoots(prefix, uploadID)
			}
			mpus := mpuPlaces{bucket: bucket, prefix: prefix, uploadID: uploadID, rooted: mpuRooted, skipped: mpuSkipped}
			open, err := uploadOpenUploads(ctx, s3Client, bucket, prefix, uploadID, orphan, mpuRooted...)
			if err != nil {
				return fmt.Errorf("unable to list the multipart uploads of upload %s, so nothing was deleted: %w", uploadID, err)
			}
			// The #2574 review, F1: one of an upload held rooted under the
			// root path.Join cleaned its prefix to, /x/y/uploads/<id>/, is in
			// another dataset's uploads/ tree, so a stale one there is
			// aborted only by the rule one under x/y/uploads/<id>/ is
			// (keepOthersOpen); the others are named, and left open.
			keptOpen, err := keepOthersOpen(ctx, manifest.NewStoredUploads(s3Client, bucket), m, rooted.cleanedRoots(), open)
			if err != nil {
				return fmt.Errorf("unable to check the multipart uploads of upload %s, so nothing was deleted: %w", uploadID, err)
			}

			// #1023: a copy or a move of an upload records the prefix it was
			// written under, not the one it was just read from. Its keys are
			// resolved at --prefix, so only the copy's objects are deleted; and
			// because the operator may not know it is a copy, that takes
			// --allow-relocated.
			relocated := strings.Trim(m.Prefix, "/") != strings.Trim(prefix, "/")

			// #2653: the final manifest delete reads is one a read trusts,
			// as readers judge it, before anything is planned.
			if interrupted == nil && orphan == nil {
				if err := judgeDeleteTarget(ctx, cmd.ErrOrStderr(), s3Client, kmsClient, bucket, prefix, m, src,
					trustPlaintext, trustKeys, allowUnreadable); err != nil {
					return err
				}
			}

			// Build list of all S3 keys to delete: the upload's data objects
			// (chunk objects, or one object per file for a direct upload — #487),
			// then the manifest object(s).
			dataKeys := uploadObjectKeys(m, prefix)
			// #2653: of a final manifest, those in the upload's own roots,
			// and the chunks and files a version prune compacted names in
			// the root of a version it deleted (containedKeys,
			// judgeOutside). Any other object it names refuses the delete,
			// before anything is planned, in a dry run too, unless
			// --allow-outside-objects takes it; that flag leaves one in
			// another upload's root that holds its manifest in place. A
			// partial manifest's are taken from its own roots alone
			// (partialDataKeys).
			var cont containment
			var judged *outsideJudgment // refused, or not, once the manifests here are read (keepNamed)
			if interrupted == nil && orphan == nil {
				cont = containedKeys(m, prefix, uploadID, rooted)
				j, err := judgeOutside(ctx, s3Client, bucket, prefix, uploadID, rooted, cont, allowOutside)
				if err != nil {
					return fmt.Errorf("unable to check the objects of upload %s, so nothing was deleted: %w", uploadID, err)
				}
				judged = &j
				// #2781 review, round 1: those in another upload root are
				// looked for, and kept and listed (keepRooted).
				cont.rooted = j.rooted
				dataKeys = slices.Concat(cont.own, cont.kept, j.taken, slices.Sorted(maps.Keys(j.rooted)))
			}

			// Add the manifest object(s): every key a final manifest of this
			// upload may have, plaintext and encrypted (#479), compressed or not,
			// at the normalized location and where a writer before #1012 put it.
			// Building "<prefix>/uploads/<id>/…" by hand named only the legacy
			// "/uploads/…" at a bucket root, so delete removed a root upload's
			// data and left its manifest. Only the keys that exist are counted
			// and deleted (#1310).
			manifestKeys := append(manifest.ManifestObjectKeys(prefix, uploadID), rooted.manifestKeys()...) // #2141
			// #2568: the roots of the upload under the prefix as path.Join
			// cleaned it, where a direct upload before v0.52.0 stored its
			// files.
			var cleanedRoots []string
			if interrupted != nil || orphan != nil {
				// #1534: a partial manifest is rewritten as its run goes, not
				// written once, so only the objects under the upload's own
				// uploads/<id>/ are taken from it. It goes last, as a final
				// manifest does, so a re-run can still find what is left.
				// #1563: with no manifest, every object under them is
				// found by listing them (below).
				// #2568: and its files in its own roots under the prefix
				// cleaned, which it deletes as a final manifest's there.
				cleanedRoots = cleanedUploadRoots(prefix, uploadID, rooted)
				dataKeys = partialDataKeys(m, prefix, dataKeys, rooted.sweepRoots(prefix, uploadID), cleanedRoots)
				manifestKeys = append(manifestKeys, partialManifestKeys(prefix, uploadID)...)
			}
			keysToDelete := append(append([]string(nil), dataKeys...), manifestKeys...)
			// #2964 review, round 2, 1: what the upload's manifest, final or
			// partial, names, for a file in a nested root in its files/
			// (nestedUploads.named): none for one with no manifest, or whose
			// partial manifest can't be read, whatever its sweep lists, as
			// the keys it deletes grow by.
			namesOwn := map[string]bool{}
			if orphan == nil && (interrupted == nil || interrupted.unreadable == nil) {
				for _, k := range dataKeys {
					namesOwn[k] = true
				}
				namedKeysOf(m, prefix, func(k string) { namesOwn[k] = true })
			}

			// #592/#919/#1022: refuse a delete that would strand another upload.
			// The same check runs again just before deleting (#1025). It is
			// given every key the upload may have, so it guards them all.
			guard, err := checkDeleteGuard(ctx, s3Client, kmsClient, bucket, prefix, uploadID, guardTarget(m, interrupted, orphan),
				keysToDelete)
			if err != nil {
				return err
			}
			// #3053: the full versions whose time --as-of counts them from
			// the delete would lower, which it stores again recording that
			// time, and which of them it can't, which refuse the delete
			// unless --allow-undated-replacement, in a dry run too. Checked
			// before it writes anything, and shown in the summary.
			stampsShown := checkDeleteStamps(ctx, s3Client, bucket, prefix, uploadID, guard)
			// #2653 review round 5, B5: an object in another upload's root
			// that another manifest here names is that upload's, kept as
			// v0.54.0 kept it, and the rest deleted; only one no manifest
			// names refuses the delete. Nothing has been deleted yet.
			if judged != nil {
				judged.keepNamed(guard.all, prefix, uploadID)
				if err := judged.refusal(bucket, uploadID); err != nil {
					return err
				}
				judged.printKept(termsafe.Stdout(), bucket)
			}
			// #2988 review, round 4: the versions, and an interrupted
			// upload's own partial manifest, judge whether its final
			// manifest may be where S3 refused its read and listing. For one
			// with no manifest, the probe's note says where it couldn't look.
			judgedBy := guard.all
			if interrupted != nil && interrupted.unreadable == nil && m != nil {
				judgedBy = append(slices.Clip(guard.all), m)
			}
			unseenNote := cmd.ErrOrStderr()
			if orphan != nil {
				unseenNote = io.Discard
			}
			if err := unseen.judge(unseenNote, bucket, prefix, uploadID, rootedEvidence(uploadID, judgedBy)); err != nil {
				return err
			}
			if err := orphanProbe.judge(cmd.ErrOrStderr(), bucket, prefix, uploadID, guard.all); err != nil {
				return err
			}
			guard.report(uploadID, overrides)
			warnBackupsUnread(cmd.ErrOrStderr(), uploadID, guard.pinUnread, nil) // #2826, in a dry run too
			// #1561: a fleet writer building on this upload doesn't refuse
			// the delete, but its operator should stop it first.
			if w := liveWriterWarning(ctx, termsafe.Stdout(), s3Client, bucket, prefix, uploadID, time.Now()); w != "" {
				termsafe.Print(w)
			}
			// #1940 design, PR 5: nor does the version hold a file a balance
			// before v0.52.0 moved that verify --deep fails: the delete
			// removes the chunk that holds its own bytes, which balance
			// --repair points it back at. #2432: nor, without
			// --accept-unresolved, one whose order can't be told; nor does a
			// version that depends on it hold such a file a balance of it
			// moved, as --allow-dependents leaves one. A copy is checked, and
			// warns only (misbalancedTarget).
			var misbalanced *misbalancedGuard
			if check, copied := misbalancedTarget(m, src, interrupted != nil, orphan != nil, bucket, prefix); check {
				versions := []guardVersion{{m: m, copied: copied}}
				if copied == "" {
					deps := guard.dependents()
					for _, d := range guard.finals {
						if d.UploadID != uploadID && slices.Contains(deps, d.UploadID) {
							versions = append(versions, guardVersion{m: d, by: []string{uploadID},
								copied: copiedUpload(d, "", bucket, prefix)})
						}
					}
				}
				if misbalanced, err = checkMisbalanced(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, versions,
					acceptUnresolved, true); err != nil {
					return err
				}
				misbalanced.report(termsafe.Stdout(), cmd.ErrOrStderr(), "delete")
			}
			const misbalancedWhy = "Deleting the version deletes the chunks a repair or a check of such a file reads " +
				"(#1940)"

			// #1310: count, list and delete the objects that exist. Most of the
			// keys above are names the upload may have used (the manifest's
			// other forms, the pre-#1012 locations), and counting them all
			// reported "9 S3 objects" for a direct upload that holds 2.
			// #1637: an object at an earlier release's key is deleted only
			// when it can't be another upload's.
			priors := uploadPriorKeys(m, prefix)
			ownObjects := uploadOwnObjectKeys(m, prefix) // #2088 review, R2
			// #2689 review round 4: of those, the files of the uploads a
			// prune before v0.52.0 merged into this version, said apart.
			mergedFile := manifest.NewObjectKeys(m, prefix).CompactedRootFile
			// #2126: and the copies of its files a resume kept under the
			// prefix cleaned, of those it may list. #1534: an interrupted
			// upload's in its own roots there alone (#2568), as a copy's
			// partial manifest names the original's.
			allCopies := uploadCleanedCopies(m, prefix)
			if interrupted != nil || orphan != nil {
				maps.DeleteFunc(allCopies, func(k string, _ bool) bool { return len(underRoots([]string{k}, cleanedRoots)) == 0 })
			}
			// #2567 review: these failures name the upload read, as the
			// summary does (#2521), not the one a copy's partial manifest
			// records.
			named := uploadID + partialCopiedFrom(termsafe.Stderr(), m.UploadID, uploadID)
			found, err := listableCopies(ctx, s3Client, bucket, prefix, allCopies)
			if err != nil {
				return fmt.Errorf("unable to list the objects of upload %s, so nothing was deleted: %w", named, err)
			}
			copies := found.listable
			keysToDelete = slices.DeleteFunc(keysToDelete, func(k string) bool {
				_, c := allCopies[k]
				_, ok := copies[k]
				return c && !ok
			})
			// #2147 review, R1: naming each it would delete, a nested one
			// being kept anyway.
			warnUnlistedCopies(cmd.ErrOrStderr(), bucket, prefix, found.deniedRoots, unnested(found.denied), "this upload's",
				"delete", "manifest")
			// #2572 review, I1: the objects an interrupted upload's delete
			// takes outside its own uploads/<id>/ are dated, as those under
			// it are (#1621), so a run still storing them refuses it. N3:
			// its root under the prefix cleaned is looked at whenever its
			// partial manifest may be a direct upload's, as one saved
			// before the run stored a file names none; one it can't list,
			// or whose upload can't be told, is said not looked at.
			var dated []string
			var cleanedNotLooked string
			if interrupted != nil {
				outside, must := interruptedOutsideRoots(m, prefix, uploadID, rooted, cleanedRoots, keysToDelete,
					interrupted.unreadable == nil)
				if c := cleanedUploadRoot(prefix, uploadID); c != "" && interrupted.unreadable != nil {
					cleanedNotLooked = cleanedNotLookedAt(bucket, prefix, c, "the partial manifest that would say whether "+
						"this upload was one can't be read")
				}
				for _, r := range outside {
					newest, err := newestUnder(ctx, s3Client, bucket, r)
					switch {
					case err != nil && must[r]:
						return fmt.Errorf("unable to list the objects of upload %s, so nothing was deleted: %w", named, err)
					case err != nil:
						cleanedNotLooked = cleanedNotLookedAt(bucket, prefix, r, fmt.Sprintf("it can't be listed (%v)", err))
						continue
					}
					interrupted.date(bucket, r, newest)
					dated = append(dated, r)
				}
			}
			// #2568: an interrupted upload's files/ root under the prefix
			// cleaned is listed whole, for the files its run stored there
			// after it last saved the partial manifest, which it never
			// names.
			whole, leftRoot := rooted.listed(), ""
			if c := cleanedUploadRoot(prefix, uploadID); rooted == nil && c != "" && slices.Contains(dated, c) {
				leftRoot = manifest.CleanedFilesRoot(prefix, uploadID)
				whole = []string{leftRoot}
			}
			present, listed, err := existingObjectsIn(ctx, s3Client, bucket, prefix, keysToDelete, priors, whole)
			if err != nil {
				return fmt.Errorf("unable to list the objects of upload %s, so nothing was deleted: %w", named, err)
			}
			stored := maps.Clone(present)
			dataKeys, manifestKeys = present.only(dataKeys), present.only(manifestKeys)
			// #2568: they go with it, by the rule a resume's sweep deletes
			// them by (#2111): one in no upload root that holds an upload's
			// manifest, as an object at a prior key is deleted
			// (deletablePriors), and none in an upload root below the
			// upload's own there (#2125 review B1′), nor one another upload
			// names (#1021).
			// #2572 review, N1: they aren't among the keys the guard checks,
			// as those under uploads/<id>/ the manifest doesn't name aren't
			// (#1432), but are split again just before the delete.
			leftovers, keptLeft, keptLeftBy := splitNamedByOthers(cleanedLeftovers(listed, leftRoot, keysToDelete), guard.all, prefix,
				uploadID)
			for _, k := range leftovers {
				priors[k], present[k] = nil, listed[k]
				if manifest.InUploadRootBelow(strings.TrimSuffix(leftRoot, "files/"), k) {
					ownObjects[k] = true
				}
			}
			dataKeys = append(dataKeys, leftovers...)
			dataKeys, keptPriors, err := deletablePriors(ctx, manifest.NewStoredUploads(s3Client, bucket), dataKeys, priors, ownObjects, present)
			if err != nil {
				return fmt.Errorf("unable to check the objects of upload %s, so nothing was deleted: %w", named, err)
			}
			// #2781: nor, whatever the flags, one at such a key in an upload
			// root other than this upload's, which may be another dataset's
			// data, as a compacted version's ancestors' roots hold theirs.
			dataKeys, keptRooted := cont.keepRooted(dataKeys)
			// #2653 review round 4, finding 5: nor, without consent, one at
			// another key of an object it names that is in no upload root
			// of the prefix, as a planted manifest places a chunk's prior key.
			if err := cont.derivedRefusal(bucket, uploadID, dataKeys, allowOutside); err != nil {
				return err
			}
			for _, k := range slices.Concat(keptPriors, keptRooted) {
				delete(present, k) // not this upload's to count or delete
			}
			// #2572 review, I1: and a multipart upload in the root it takes
			// them from, where such a run stores a large file: one
			// receiving parts refuses the delete, and a stale one goes
			// with it, but for one that may be another upload's
			// (keepOthersOpen).
			var mpuCleaned string
			if c := strings.TrimSuffix(leftRoot, "files/"); leftRoot != "" && len(underRoots(dataKeys, []string{c})) > 0 {
				co, kept, err := cleanedOpenUploads(ctx, s3Client, manifest.NewStoredUploads(s3Client, bucket), m, bucket, c)
				if err != nil {
					return fmt.Errorf("unable to list the multipart uploads of upload %s, so nothing was deleted: %w", uploadID, err)
				}
				open.add(co)
				mpuCleaned, mpus.cleaned = c, []string{c}
				keptOpen = append(keptOpen, kept...)
			}
			// #2567 review, I1: a partial manifest's objects are taken only
			// from under the upload's own roots, so only those under a root
			// existingObjectsIn listed whole are looked for, in what it
			// listed. A copy's names the original's, which were counted gone.
			// Round 2: the roots listed are its sweep roots, and, for one held
			// rooted, the root path.Join cleaned its prefix to (#2143), where
			// a file missing is gone, though nothing there is swept.
			// #2568: and each of its roots under the prefix cleaned that
			// holds a key it looked for, which it found in what it listed,
			// or by the key (stored).
			seen, listedRoots := present, []string(nil)
			if interrupted != nil || orphan != nil {
				seen = maps.Clone(listed)
				maps.Copy(seen, stored)
				looked := slices.DeleteFunc(slices.Clone(cleanedRoots), func(r string) bool {
					return len(underRoots(keysToDelete, []string{r})) == 0
				})
				for _, r := range slices.Concat(rooted.sweepRoots(prefix, uploadID), rooted.listed(), looked) {
					if !slices.Contains(listedRoots, r) {
						listedRoots = append(listedRoots, r)
					}
				}
			}
			gone, outside := missingDataObjects(m, prefix, seen, listedRoots)
			// #1432: the upload's own uploads/<id>/ can hold objects its
			// manifest doesn't name: a partial manifest whose delete failed,
			// the chunks of an interrupted run. They go with it, before the
			// manifest, unless another upload names one (#1021): that object
			// is its data, and is kept.
			// #2141: and under /p/uploads/<id>/, for an upload held rooted.
			unlisted, kept, keptBy := splitNamedByOthers(unlistedObjectsIn(listed, rooted.sweepRoots(prefix, uploadID), keysToDelete),
				guard.all, prefix, uploadID)
			// #2472 review, N2: and the objects under the root path.Join
			// cleaned the prefix to that the manifest doesn't name, which
			// are kept, are named.
			keptCleaned := unlistedObjectsIn(listed, rooted.cleanedRoots(), keysToDelete)
			for _, k := range unlisted {
				present[k] = listed[k]
			}
			objectKeys := append(append(append([]string(nil), dataKeys...), unlisted...), manifestKeys...)
			storedSize := present.total(objectKeys)
			// #2688: and what the upload's root under the prefix cleaned
			// holds that it doesn't take, which is said, and kept. #2782
			// review, round 2: listed once the keys the delete takes are
			// final, so an object at one it looked at and kept is said.
			// Round 3: on every path, whatever the manifest records there.
			// It is only said: the budget store's record lists that root
			// itself, and counts it whole (wholeCleanedRoot). Round 4: where
			// the upload may have stored there, which the manifest read, its
			// copies and this listing say (cleanedLeft.stored).
			inCleaned := withCleanedCopies(cleanedFilesOf(prefix, m), prefix, found, m)
			strays := listCleanedLeft(ctx, s3Client, bucket, prefix, uploadID, objectKeys, inCleaned)
			// #2877: and nothing it deletes, or aborts, is in, or beside, an
			// upload root nested in its own that holds what CargoShip writes
			// in an upload's root, in a dry run too, unless
			// --allow-nested-uploads: another upload may be stored there,
			// which a release before v0.56.0 deleted with it. What it listed
			// whole is looked at as listed, the root under the prefix
			// cleaned too (strays, which it only says and counts); the rest
			// of its roots that hold what it takes are listed.
			nested := newNestedUploads(prefix, nil, rooted.sweepRoots(prefix, uploadID), rooted.listed(),
				cleanedUploadRoots(prefix, uploadID, rooted), mpuRooted, mpus.cleaned)
			// #2964: a file under a nested root's files/ that this upload's
			// manifest, final or partial, doesn't name marks the root: a
			// direct upload stored there that saved no manifest yet. One
			// with no manifest names nothing.
			nested.named = func(k string) bool { return namesOwn[k] }
			// #2964 review, round 1: the name counts only in its own files/,
			// where its tree is, unless it is chunked, as a planted manifest
			// can name each file of a B that saved none.
			if filesTree(m) {
				nested.addTrees(nested.own...)
			}
			nestedMPURoots := slices.Concat(uploadRoots(prefix, uploadID), mpuRooted, mpus.cleaned)
			nestedSaw := nestedSeen{
				objects:        slices.Collect(maps.Keys(listed)),
				objectRoots:    slices.Concat(uploadRoots(prefix, uploadID), whole),
				multiparts:     openKeys(open, keptOpen),
				multipartRoots: nestedMPURoots,
			}
			if strays.root != "" && strays.failed == nil {
				nestedSaw.objects = append(nestedSaw.objects, slices.Collect(maps.Keys(strays.objects))...)
				nestedSaw.objectRoots = append(nestedSaw.objectRoots, strays.root)
			}
			if err := nested.look(ctx, s3Client, bucket, objectKeys, mpuKeys(open.stale), nestedSaw, false); err != nil {
				if !allowNested {
					return fmt.Errorf("unable to look for an upload stored inside the roots of upload %s, so nothing was "+
						"deleted: %w (--%s deletes it without looking)", named, err, allowNestedUploadsFlag)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  Unable to look for an upload stored inside the roots of upload "+
					"%s, which --%s deletes with it: %v\n", named, allowNestedUploadsFlag, err)
			}
			touched := nested.touching(slices.Concat(objectKeys, mpuKeys(open.stale)))
			nestedRefusal := func() error {
				if allowNested {
					return nil
				}
				return touched.refusal(bucket, fmt.Sprintf("refusing to delete upload %s, so nothing was deleted", uploadID),
					"upload "+uploadID+"'s", nested.named)
			}

			// #1891: and the files it takes out of its dataset. Nothing
			// depends on a version that a later full version replaced, so the
			// guard let its delete drop the files that full version left out,
			// which dataset prune refuses to drop. An interrupted upload, or
			// one with no manifest, is no version of a dataset.
			// #1742 (the #1988 review): planned from the objects the delete
			// removes. Planned from every key the upload may have, before the
			// listing, a kept version that reads its file at an earlier
			// release's key kept as another upload's lost it, and the delete
			// was refused for a file that stays.
			var drops *deleteDrops
			if interrupted == nil && orphan == nil {
				if drops, err = dropsBeforeThePrompt(ctx, termsafe.Stdout(), m, uploadID, guard, prefix, objectKeys, allowDropping,
					deletePins(s3Client, bucket, prefix, allowDropping)); err != nil {
					return err
				}
			}

			if relocated {
				printRelocated(termsafe.Stdout(), uploadID, prefix, m)
			}
			if note := relocatedNote(uploadID, src.RelocatedFrom); note != "" {
				termsafe.Print("\n" + note)
			}

			// Show what will be deleted
			switch {
			case orphan != nil:
				termsafe.Printf("\n⚠️  Will delete upload with no manifest: %s\n", m.UploadID)
				if orphan.objects == 0 { // #2484: it has only multipart uploads, which it was found by
					termsafe.Printf("   Manifest:         none, final or partial, and no object: only multipart uploads are open under it\n")
				} else {
					termsafe.Printf("   Manifest:         none, final or partial; its newest object was written %s (%s)\n",
						orphan.written.Format(time.RFC3339), humanize.Time(orphan.written))
				}
			case interrupted != nil:
				// #2521: the upload deleted is the one read, uploadID. A copy's
				// partial manifest isn't re-keyed (#2514), so m records the
				// upload it was copied from, which was named here as deleted.
				termsafe.Printf("\n⚠️  Will delete interrupted upload: %s%s\n", uploadID, partialCopiedFrom(termsafe.Stdout(), m.UploadID, uploadID))
				termsafe.Printf("   Final manifest:   none; its partial manifest was saved %s (%s)\n",
					interrupted.saved.Format(time.RFC3339), humanize.Time(interrupted.saved))
			default:
				termsafe.Printf("\n⚠️  Will delete upload: %s\n", m.UploadID)
			}
			unreadablePartial := interrupted != nil && interrupted.unreadable != nil // #1714
			switch {
			case orphan != nil:
				// No manifest says what the objects hold.
			case unreadablePartial:
				termsafe.Printf("   Partial manifest: can't be read, so what the upload holds isn't known: every object under "+
					"uploads/%s/ is deleted\n", uploadID)
			case m.IsDirectUpload():
				termsafe.Printf("   Files:            %s files\n", humanize.Comma(m.TotalFiles))
				// #1310: no compressed size, shards or chunks to report.
				termsafe.Printf("   Size:             %s\n", humanize.Bytes(uint64(m.TotalBytes)))
				termsafe.Printf("   Storage:          %s\n", manifest.DirectStorageLabel)
			default:
				// #2686: of the chunks m names, as list reports it (#2679).
				totalCompressedSize := compressedSizeOf(m, false)
				termsafe.Printf("   Files:            %s files\n", humanize.Comma(m.TotalFiles))
				termsafe.Printf("   Size:             %s (uncompressed)\n", humanize.Bytes(uint64(m.TotalBytes)))
				termsafe.Printf("   Compressed:       %s\n", humanize.Bytes(uint64(totalCompressedSize)))
				termsafe.Printf("   Shards:           %d shards\n", m.ShardCount)
				termsafe.Printf("   Chunks:           %d chunks\n", m.TotalChunks)
			}
			termsafe.Printf("   S3 Objects:       %d objects (%s)\n", len(objectKeys), humanize.Bytes(uint64(storedSize)))
			if gone > 0 {
				termsafe.Printf("   Already gone:     %d data object(s) the manifest names are not in S3\n", gone)
			}
			if outside > 0 { // #2567 review round 2, D1: named by the roots, which hold uploads/<id>/ in their keys
				at := make([]string, len(listedRoots))
				for i, r := range listedRoots {
					at[i] = "s3://" + bucket + "/" + r
				}
				termsafe.Printf("⚠️ Not looked at:    %d data object(s) the partial manifest names outside the roots delete lists, "+
					"%s; they aren't checked for, and aren't deleted\n", outside, strings.Join(at, ", "))
			}
			if len(unlisted) > 0 && orphan == nil && !unreadablePartial {
				termsafe.Printf("   Not in manifest:  %d object(s) under %s the manifest doesn't name "+
					"(a partial manifest, chunks of an interrupted run); deleted with it\n", len(unlisted),
					rooted.unlistedWhere(bucket, prefix, uploadID, unlisted)) // #2472 review, N5
			}
			printCleanedFiles(termsafe.Stdout(), bucket, manifest.NewObjectKeys(m, prefix), dataKeys, leftovers, leftRoot) // #2568
			termsafe.Print(cleanedNotLooked)                                                                               // #2572 review, N3
			printKeptUnderCleanedRoot(termsafe.Stdout(), bucket, keptCleaned, uploadID)
			// #2688; the #2782 review, round 5, 2: what no other line names.
			// Round 6, 2: keptCleaned among them, which the line above names.
			strays.saidElsewhere(kept, keptLeft, keptPriors, keptRooted, keptCleaned).print(termsafe.Stdout(), bucket, prefix)
			if n := len(open.stale); n > 0 {
				termsafe.Printf("   Incomplete:       %d multipart upload(s) under %s that received no part for over %s; "+
					"aborted with it (S3 bills their parts until they are)\n", n, mpus.where(mpuKeys(open.stale)), orphanQuietPeriod)
			}
			printKeptOpen(termsafe.Stdout(), bucket, slices.Concat(rooted.cleanedRoots(), mpus.cleaned), keptOpen)
			printKept(uploadID, kept, keptBy)
			printKeptAt(termsafe.Stdout(), bucket, leftRoot, keptLeft, keptLeftBy)
			printDeleteKeptRooted(termsafe.Stdout(), bucket, keptRooted, cont.rootOf) // #2781
			printCleanedCopies(termsafe.Stdout(), bucket, copies, dataKeys, printKeptMergedFiles(termsafe.Stdout(), bucket, prefix,
				printKeptUnderCleanedRoots(termsafe.Stdout(), bucket, cleanedRoots, keptPriors, ownObjects, allCopies), mergedFile),
				"it", "this upload's")
			if allowNested {
				touched.printTaken(termsafe.Stdout(), bucket, "   ") // #2877
			}
			// #3053: and the versions it stores again before it deletes.
			stampsShown.print(termsafe.Stdout(), uploadID)
			if !m.CreatedAt.IsZero() { // an unreadable partial manifest records none (#1714)
				termsafe.Printf("   Created:          %s (%s)\n", // #1254: humanize.Time says "ago"
					m.CreatedAt.Format(time.RFC3339),
					humanize.Time(m.CreatedAt))
			}
			termsafe.Println()
			stampsRefusal := stampsShown.refusal(uploadID, guard.finals, allowUndated) // #3053
			if allowUndated {
				stampsShown.warn(cmd.ErrOrStderr(), uploadID)
			}

			// Dry run - just show what would be deleted
			if dryRun {
				termsafe.Println("🔍 Dry run - would delete:")
				for i, key := range objectKeys {
					if i < 10 {
						termsafe.Printf("   - s3://%s/%s\n", bucket, termsafe.LineFor(termsafe.Stdout(), key)) // #2879
					} else if i == 10 {
						termsafe.Printf("   ... and %d more objects\n", len(objectKeys)-10)
						break
					}
				}
				termsafe.Printf("\nTotal: %d S3 objects\n", len(objectKeys))
				if len(open.stale) > 0 {
					termsafe.Printf("\n🔍 Dry run - would abort %d multipart upload(s):\n", len(open.stale))
					printOpenUploads(bucket, open.stale)
				}
				mpus.notListed(termsafe.Stdout()) // #2511 review 2, N-d
				// #1464: a dry run of a delete that would be refused exits 1, as
				// the delete would, so a script's dry run catches it. It exited 0.
				refused := printRefusals(guard.refusal(uploadID, overrides))
				if relocated && !allowRelocated {
					termsafe.Println("\n⛔ This delete would be REFUSED without --allow-relocated (a copied or moved upload).")
					refused = true
				}
				// #1563, #1616, #1891, #1940, #2877, #3053, and #3155 review,
				// round 3: a run of the upload on this machine holds its lock.
				if printRefusals(interrupted.refusal(uploadID), orphan.refusal(uploadID), open.refusal(bucket, uploadID),
					drops.refusal(prefixURL(bucket, prefix), allowDropping), misbalanced.refusal("delete", misbalancedWhy),
					nestedRefusal(), stampsRefusal, deleteLocked(uploadID, nestedLocks(allowNested, touched)...)) || refused {
					return ErrSilent
				}
				return nil
			}

			if relocated && !allowRelocated {
				return fmt.Errorf("refusing to delete %s: its manifest records prefix %q but was read from %q, so it is a copied or moved upload; "+
					"re-run with --allow-relocated to delete the objects under %q (anything under %q is not touched)",
					m.UploadID, m.Prefix, prefix, prefix, m.Prefix)
			}

			// #592: refuse a chain-stranding delete before touching S3, and
			// #1534, #1563, #1616, #1891, #1940, #2877, #3053.
			if err := firstRefusal(guard.refusal(uploadID, overrides), interrupted.refusal(uploadID), orphan.refusal(uploadID),
				open.refusal(bucket, uploadID), drops.refusal(prefixURL(bucket, prefix), allowDropping),
				misbalanced.refusal("delete", misbalancedWhy), nestedRefusal(), stampsRefusal); err != nil {
				return err
			}
			// #3155 review, round 3: held until the delete is done, as every
			// delete under the upload's uploads/<id>/ holds it (#3137).
			// Round 4: and of each nested upload it deletes with it.
			locks, err := lockDelete(cmd.ErrOrStderr(), uploadID, nestedLocks(allowNested, touched)...)
			if err != nil {
				return err
			}
			defer locks.release()

			// Confirmation prompt (unless --yes)
			if !yes {
				termsafe.Printf("⚠️  WARNING: This will permanently delete %d S3 objects (%s)\n",
					len(objectKeys),
					humanize.Bytes(uint64(storedSize)))
				termsafe.Printf("   Type 'yes' to confirm deletion: ")

				reader := bufio.NewReader(os.Stdin)
				response, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("failed to read confirmation: %w", err)
				}

				response = strings.TrimSpace(strings.ToLower(response))
				if response != "yes" {
					termsafe.Println("❌ Deletion cancelled")
					return ErrSilent // #1464: nothing deleted, so not exit 0
				}
			}

			// #1025: the operator can sit at the prompt for minutes, and an agent
			// or a cron sync can chain a new version through this upload
			// meanwhile. Re-list and re-check immediately before deleting, as
			// prune re-checks before it rewrites or deletes anything.
			//
			// #2047: what is re-checked last is what most likely changed. For an
			// upload with a final manifest that is a version chained onto it, as
			// a sync builds on the newest version, so its dependents go last;
			// checked first, they missed a version written during the re-checks
			// that followed, and the delete broke its chain. An interrupted
			// upload, or one with no manifest, is what a resume finishes, and no
			// version builds on one, so its own state goes last (#1534, #1563).
			// After the last come the aborts, made only when a run left a
			// multipart upload stale, and the accrual record's listing, made only
			// with a budget store. Closing the window needs a lock across
			// objects, which S3 doesn't offer (#1621). The aborts come after
			// every re-check, so a refusal changes nothing.
			recheckOwn := func() error {
				// #1534: an interrupted upload may have been resumed meanwhile.
				if interrupted != nil {
					now, err := listUploadManifestState(ctx, s3Client, bucket, prefix, uploadID)
					if err != nil {
						return fmt.Errorf("unable to re-check upload %s just before the delete, so nothing was deleted: %w", uploadID, err)
					}
					for _, r := range dated { // #2572 review, I1
						newest, err := newestUnder(ctx, s3Client, bucket, r)
						if err != nil {
							return fmt.Errorf("unable to re-check upload %s just before the delete, so nothing was deleted: %w", uploadID, err)
						}
						now.date(bucket, r, newest)
					}
					if err := now.refusal(uploadID); err != nil {
						return fmt.Errorf("%w (found re-checking just before the delete)", err)
					}
				}
				// #1563: a run with no manifest may have resumed writing, or saved one.
				var orphanNow *orphanState
				if orphan != nil {
					now, err := listOrphanState(ctx, s3Client, bucket, prefix, uploadID)
					if err != nil {
						return fmt.Errorf("unable to re-check upload %s just before the delete, so nothing was deleted: %w", uploadID, err)
					}
					if err := now.refusal(uploadID); err != nil {
						return fmt.Errorf("%w (found re-checking just before the delete)", err)
					}
					// #2484: a re-check that can't list the multipart uploads
					// under the rooted roots the first look listed would leave
					// a stale one there open, and say nothing of it. #2511
					// review, N2: nor may it act on what the summary and the
					// prompt didn't show, a listing that failed before and
					// lists now, or fails otherwise.
					if err := recheckedRootedOpen(uploadID, bucket, orphan.rootedOpen, now.rootedOpen); err != nil {
						return err
					}
					orphanNow = &now
				}
				// #1616: a run may have started storing a chunk there meanwhile;
				// what is aborted is what is stale now.
				now, err := uploadOpenUploads(ctx, s3Client, bucket, prefix, uploadID, orphanNow, mpuRooted...)
				if err != nil {
					return fmt.Errorf("unable to re-check the multipart uploads of upload %s just before the delete, so nothing was deleted: %w", uploadID, err)
				}
				keptNow, err := keepOthersOpen(ctx, manifest.NewStoredUploads(s3Client, bucket), m, rooted.cleanedRoots(), now) // the #2574 review, F1
				if err != nil {
					return fmt.Errorf("unable to re-check the multipart uploads of upload %s just before the delete, so nothing was deleted: %w", uploadID, err)
				}
				if mpuCleaned != "" { // #2572 review, I1
					co, kept, err := cleanedOpenUploads(ctx, s3Client, manifest.NewStoredUploads(s3Client, bucket), m, bucket, mpuCleaned)
					if err != nil {
						return fmt.Errorf("unable to re-check the multipart uploads of upload %s just before the delete, so nothing was deleted: %w", uploadID, err)
					}
					now.add(co)
					keptNow = append(keptNow, kept...)
				}
				keptOpen = keptNow
				if err := now.refusal(bucket, uploadID); err != nil {
					return fmt.Errorf("%w (found re-checking just before the delete)", err)
				}
				open = now
				return nil
			}
			ownLast := interrupted != nil || orphan != nil
			if !ownLast {
				if err := recheckOwn(); err != nil {
					return err
				}
			}
			// #1637: an object at an earlier release's key that another upload
			// stored meanwhile is kept.
			dataKeys, keptPriorsNow, err := deletablePriors(ctx, manifest.NewStoredUploads(s3Client, bucket), dataKeys, priors, ownObjects, present)
			if err != nil {
				return fmt.Errorf("unable to re-check the objects of upload %s just before the delete, so nothing was deleted: %w",
					named, err)
			}
			keptPriors = append(keptPriors, keptPriorsNow...)
			dataKeys, keptRootedNow := cont.keepRooted(dataKeys) // #2781
			keptRooted = append(keptRooted, keptRootedNow...)
			if err := cont.derivedRefusal(bucket, uploadID, dataKeys, allowOutside); err != nil { // #2653 review round 4, finding 5
				return fmt.Errorf("%w (found re-checking just before the delete)", err)
			}
			// #2653: and an object outside its own roots in the root of
			// another upload that stored its manifest meanwhile.
			var outsideNow *outsideJudgment
			if interrupted == nil && orphan == nil {
				j, err := judgeOutside(ctx, s3Client, bucket, prefix, uploadID, rooted, cont, allowOutside)
				if err != nil {
					return fmt.Errorf("unable to re-check the objects of upload %s just before the delete, so nothing was deleted: %w",
						named, err)
				}
				outsideNow = &j
			}
			again, err := checkDeleteGuard(ctx, s3Client, kmsClient, bucket, prefix, uploadID, guardTarget(m, interrupted, orphan),
				keysToDelete)
			if err != nil {
				return err
			}
			if outsideNow != nil {
				outsideNow.keepNamed(again.all, prefix, uploadID) // #2653 review round 5, B5
				if err := outsideNow.refusal(bucket, uploadID); err != nil {
					return fmt.Errorf("%w (found re-checking just before the delete: the uploads here changed while it waited for confirmation)", err)
				}
				// One whose root holds its upload's manifest now, and that a
				// manifest here names, or with --allow-outside-objects any
				// such one, is left in place.
				now := outsideNow.keptKeys()
				n := len(dataKeys)
				if dataKeys = slices.DeleteFunc(dataKeys, func(k string) bool { return now[k] }); len(dataKeys) < n {
					outsideNow.printKept(termsafe.Stdout(), bucket)
				}
			}
			warnBackupsUnread(cmd.ErrOrStderr(), uploadID, again.pinUnread, guard.pinUnread) // #2826
			if err := again.refusal(uploadID, overrides); err != nil {
				again.report(uploadID, overrides)
				return fmt.Errorf("%w (found re-checking just before the delete: the uploads here changed while it waited for confirmation)", err)
			}
			// #2839 review, finding 3: and a backup only the re-check
			// finds, which --allow-dependents lets the delete go past, is
			// said before anything is deleted, as the first check's is.
			// Round 2, finding 4: so is one other than the first check's.
			if again.pin != nil && !samePin(guard.pin, again.pin) {
				again.reportPin(uploadID, overrides)
			}
			// #1432: an upload written while it waited may name one of the
			// objects the manifest doesn't; that one is kept too.
			unlisted, keptNow, keptByNow := splitNamedByOthers(unlisted, again.all, prefix, uploadID)
			kept, keptBy = append(kept, keptNow...), unionIDs(keptBy, keptByNow)
			// #2572 review, N1: and of the files under the prefix cleaned its
			// partial manifest doesn't name, those it still deletes.
			if len(leftovers) > 0 {
				deleting := make(map[string]bool, len(dataKeys))
				for _, k := range dataKeys {
					deleting[k] = true
				}
				_, keptNow, keptByNow := splitNamedByOthers(slices.DeleteFunc(slices.Clone(leftovers), func(k string) bool {
					return !deleting[k]
				}), again.all, prefix, uploadID)
				for _, k := range keptNow {
					delete(deleting, k)
				}
				dataKeys = slices.DeleteFunc(dataKeys, func(k string) bool { return !deleting[k] })
				keptLeft, keptLeftBy = append(keptLeft, keptNow...), unionIDs(keptLeftBy, keptByNow)
			}
			objectKeys = append(append(append([]string(nil), dataKeys...), unlisted...), manifestKeys...)
			// #1891: a version written meanwhile may leave out what this one
			// holds, as a sync --force does. #1742: planned from the objects
			// the delete removes, as re-checked.
			if !ownLast {
				if err := dropsAfterThePrompt(ctx, termsafe.Stdout(), m, uploadID, again, prefix, objectKeys, drops,
					prefixURL(bucket, prefix), allowDropping, deletePins(s3Client, bucket, prefix, allowDropping)); err != nil {
					return err
				}
			}
			if ownLast {
				if err := recheckOwn(); err != nil {
					return err
				}
			}
			// #2877: and nothing stored its first manifest, chunk or
			// multipart upload meanwhile in a nested root what it takes is
			// in, as the multipart uploads it aborts are listed again.
			if err := nested.look(ctx, s3Client, bucket, objectKeys, mpuKeys(open.stale), nestedSeen{
				multiparts: openKeys(open, keptOpen), multipartRoots: nestedMPURoots}, true); err != nil {
				if !allowNested {
					return fmt.Errorf("unable to re-check for an upload stored inside the roots of upload %s just before "+
						"the delete, so nothing was deleted: %w (--%s deletes it without looking)", named, err,
						allowNestedUploadsFlag)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  Unable to look again for an upload stored inside the roots of "+
					"upload %s, which --%s deletes with it: %v\n", named, allowNestedUploadsFlag, err)
			}
			touched = nested.touching(slices.Concat(objectKeys, mpuKeys(open.stale)))
			if err := firstRefusal(nestedRefusal(), locks.take(nestedLocks(allowNested, touched)...)); err != nil {
				return fmt.Errorf("%w (found re-checking just before the delete)", err)
			}
			// #3053: then, after every re-check, the full versions whose
			// time the delete would lower, as re-checked, are stored again
			// recording the time --as-of counts them from (#3005). One the
			// summary didn't show, or one it can't store without
			// --allow-undated-replacement, stops the delete before
			// anything is deleted.
			if err := storeDeleteStamps(ctx, termsafe.Stdout(), cmd.ErrOrStderr(), s3Client, bucket, prefix, uploadID,
				stampsShown, again, allowUndated); err != nil {
				return err
			}

			// #1616: first the multipart uploads a run left open. One S3
			// refuses to abort (a role without s3:AbortMultipartUpload)
			// stops the delete before any object is deleted, so the upload
			// stays whole. Deleting the objects first left the manifest
			// naming chunks that were gone, and every re-run did the same.
			startTime := time.Now()
			aborted, abortFailed := abortOpenUploads(ctx, s3Client, bucket, open.stale)
			if len(abortFailed) > 0 {
				printAbortFailures(abortFailed)
				termsafe.Printf("   Nothing was deleted: the upload is as it was. Make sure this role may "+
					"s3:AbortMultipartUpload on %s, then run delete again.\n", mpus.grants(failedKeys(abortFailed)))
				return abortRefusedError(mpus.where(failedKeys(abortFailed)), len(abortFailed))
			}

			// Delete the data objects and those the manifest doesn't name,
			// then the manifest. #1029: a key S3 refused used to end in
			// "Deletion complete!" and exit 0. The manifest goes only once
			// every other object is gone, so a re-run can still find what is
			// left.
			termsafe.Printf("\n🗑️  Deleting %d objects...\n", len(objectKeys))

			// #1473: what S3 confirms deleted closes the upload's accrual
			// entries, from listings of its roots made just before and after
			// the deletion, on every way out once it has begun; and those of
			// the uploads whose objects its manifest names, as a compacted
			// one names its former ancestors' (#1941 review, F2).
			// #2110: and of the files a direct upload before #2052 stored
			// under the prefix cleaned, which it deletes there (#2088). #2126:
			// and the copies of its files a resume kept there, those it
			// leaves in a root S3 denies it listing too (#2147 review, M1).
			// #2141 (a): and of its objects under its rooted roots, for an
			// upload held rooted, which it deletes there. The #2583 review,
			// N2: a file there named like a manifest is a file, as
			// planRootedDelete takes it (ownFileKeys).
			var rootedRoots map[uploadAt]heldRooted
			if roots := rooted.listed(); len(roots) > 0 {
				rootedRoots = map[uploadAt]heldRooted{{prefix: prefix, id: uploadID}: {roots: roots, files: ownFileKeys(m, prefix)}}
			}
			strays = strays.leaving(objectKeys) // #2782 review, round 2: what the delete takes, as checked again
			// #2688, the #2782 review, round 3: the upload's root under the
			// prefix cleaned counted whole. Round 4: where the upload may have
			// stored there, and as v0.54.0 recorded it otherwise.
			rec := listBeforeDeletionRooted(ctx, cmd.ErrOrStderr(), s3Client, bucket, cost.CloseDelete,
				[]uploadAt{{prefix: prefix, id: uploadID}}, objectKeys, strays.bound(inCleaned, prefix, uploadID), rootedRoots)
			var confirmed []string
			defer func() { rec.record(ctx, termsafe.Stdout(), cmd.ErrOrStderr(), confirmed) }()
			// #3139: however the deletes end, a listing made then names each
			// version or interrupted upload new or changed since the re-check
			// that needs what they may have removed. The re-check judged the
			// rest, and the stamps above, stored since it, are judged again.
			removed := deleteRemoval(s3Client, kmsClient, bucket, prefix, uploadID, again)

			progress := func(done int) { termsafe.Printf("   Deleted %d/%d objects...\n", done, len(objectKeys)) }
			first := append(append([]string(nil), dataKeys...), unlisted...)
			var failed []types.Error
			confirmed, failed, err = deleteKeyBatches(ctx, removed.sent, bucket, first, 0, progress)
			if err != nil {
				return removed.checked(ctx, confirmed, fmt.Errorf("deletion incomplete: %d of %d objects deleted, "+
					"the manifest was kept: %w", len(confirmed), len(objectKeys), err))
			}
			// #2035 review round 3, Low 2: a refusal whose key XML misread
			// is no key sent; once every key sent is deleted, it is no
			// failure.
			left := manifest.UnconfirmedCount(first, confirmed, failed)
			if left == 0 {
				mconfirmed, mfailed, err := deleteKeyBatches(ctx, removed.sent, bucket, manifestKeys, len(confirmed), progress)
				confirmed = append(confirmed, mconfirmed...)
				if err != nil {
					return removed.checked(ctx, confirmed, fmt.Errorf("deletion incomplete: %d of %d objects deleted: %w",
						len(confirmed), len(objectKeys), err))
				}
				failed = append(failed, mfailed...)
				left = manifest.UnconfirmedCount(objectKeys, confirmed, failed)
			}

			duration := time.Since(startTime)
			needed := removed.checked(ctx, confirmed, nil)
			printDeleteOutcome(left, failed, needed)
			termsafe.Printf("   Objects deleted:  %d objects\n", len(confirmed))
			if aborted > 0 {
				termsafe.Printf("   Aborted:          %d multipart upload(s), and their parts\n", aborted)
			}
			termsafe.Printf("   Space freed:      %s\n", humanize.Bytes(uint64(present.total(confirmed))))
			termsafe.Printf("   Duration:         %s\n", duration.Round(time.Millisecond))
			termsafe.Printf("   Upload ID:        %s\n", uploadID)
			orphanProbe.notLookedAt(termsafe.Stdout(), bucket) // #2511 review, N5
			// #2511 review 2, N-d: and what the load and the plan said they
			// didn't look at.
			termsafe.Print(unreadRooted)
			termsafe.Print(cleanedNotLooked) // #2572 review, N3
			// #2688; the #2782 review, round 5, 2: what no other line names.
			strays.saidElsewhere(kept, keptLeft, keptPriors, keptRooted).print(termsafe.Stdout(), bucket, prefix)
			mpus.notListed(termsafe.Stdout())
			printKeptOpen(termsafe.Stdout(), bucket, slices.Concat(rooted.cleanedRoots(), mpus.cleaned), keptOpen)
			printKept(uploadID, kept, keptBy)
			printKeptAt(termsafe.Stdout(), bucket, leftRoot, keptLeft, keptLeftBy)
			printDeleteKeptRooted(termsafe.Stdout(), bucket, keptRooted, cont.rootOf) // #2781
			printCleanedCopies(termsafe.Stdout(), bucket, copies, nil, printKeptMergedFiles(termsafe.Stdout(), bucket, prefix,
				printKeptUnderCleanedRoots(termsafe.Stdout(), bucket, cleanedRoots, keptPriors, ownObjects, allCopies), mergedFile),
				"it", "this upload's")
			if allowNested {
				touched.printDeleted(termsafe.Stdout(), bucket, "   ") // #2877
			}

			if left > 0 {
				termsafe.Printf("   The manifest was kept, so re-running this delete retries the rest.\n")
				return errors.Join(incompleteDeleteError(uploadID, left, len(objectKeys)), needed)
			}
			return needed
		},
	}

	cmd.Flags().StringVarP(&bucket, "bucket", "b", "", "S3 bucket name (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "S3 prefix for upload (default: empty)")
	cmd.Flags().StringVarP(&uploadID, "upload-id", "u", "", "Upload ID to delete (or provide S3 URL as argument)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip the confirmation prompt (for automation); overrides none of the safety checks")
	cmd.Flags().BoolVar(&force, "force", false, "Deprecated alias for --yes")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be deleted without actually deleting")
	cmd.Flags().BoolVar(&allowDependents, "allow-dependents", false,
		"Delete even though newer versions chain through this upload or other uploads name its objects (they become unrestorable, "+
			"and keep none of its files: when the dataset's syncs don't track deletes, a delete that drops files no other version "+
			"holds also needs --allow-dropping-files), or the backup a prune left beside a version it compacted builds on it "+
			"(the compaction may still be undone, and the undo then chains that version to a manifest that is gone, #2826)")
	cmd.Flags().BoolVar(&allowUnreadable, "allow-unreadable", false,
		"Delete even though some upload manifests under the prefix can't be read (any of them that depends on this upload becomes unrestorable); "+
			"for an interrupted upload whose own partial manifest can't be read, delete every object under its uploads/<id>/; "+
			"for a version whose chain can't be read, judge its manifest by its own data alone")
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext) // #2653
	addTrustManifestKeyFlag(cmd, &trustKeys)            // #2653
	cmd.Flags().BoolVar(&allowOutside, "allow-outside-objects", false,
		"Also delete the objects the manifest names outside the upload's own uploads/<id>/, which delete otherwise refuses: "+
			"the files of a direct upload before v0.31.0, at PREFIX/<path>, and a chunk at the key a balance before #1637 "+
			"stored it at outside every upload root. Check the manifest is genuine first: a planted "+
			"one can name any object of the bucket. Never deletes another upload's, whose manifest is stored in its root, "+
			"nor any object in another upload root, uploads/<id>/, whatever the segment (#2781): those are left in place")
	cmd.Flags().BoolVar(&allowNested, allowNestedUploadsFlag, false, allowNestedUploadsUsage("the upload", true)) // #2877
	cmd.Flags().BoolVar(&allowRelocated, "allow-relocated", false,
		"Delete a copied or moved upload, whose manifest records a different prefix or upload ID; only its own objects, under --prefix and its own uploads/<id>/, are removed")
	cmd.Flags().BoolVar(&allowDropping, "allow-dropping-files", false,
		"Delete the last version of its dataset that holds some files though the dataset's syncs don't track deletes, "+
			"so the files leave the backup with it")
	cmd.Flags().BoolVar(&allowUndated, allowUndatedReplacementFlag, false, allowUndatedReplacementUsage) // #3053
	cmd.Flags().BoolVar(&acceptUnresolved, "accept-unresolved", false,
		"Delete though the version holds files a balance before v0.52.0 moved whose order can't be told (ORDER UNKNOWN), "+
			"accepting them as they are. It doesn't accept MISBALANCED or UNRESOLVED files; balance --repair does")

	if err := cmd.Flags().MarkDeprecated("force", "use --yes. --force now only skips the confirmation prompt; "+
		"--allow-dependents and --allow-unreadable override the safety checks it used to skip"); err != nil {
		panic(fmt.Sprintf("failed to deprecate the force flag: %v", err))
	}

	return cmd
}

// printRefusals prints each of refusals that isn't nil as a dry run's ⛔
// line, and reports whether any was.
func printRefusals(refusals ...error) bool {
	refused := false
	for _, err := range refusals {
		if err != nil {
			termsafe.Printf("\n⛔ This delete would be REFUSED: %v\n", err)
			refused = true
		}
	}
	return refused
}

// firstRefusal is the first of refusals that isn't nil: the one a delete
// that would be refused is refused with. nil when none is.
func firstRefusal(refusals ...error) error {
	for _, err := range refusals {
		if err != nil {
			return err
		}
	}
	return nil
}

// deleteLocks are the locks a delete of upload deleting holds of the runs on
// this machine of each upload whose objects it removes (#3155 review, rounds
// 3 and 4): its own, and with --allow-nested-uploads each upload's stored in
// a root nested in its own. Every delete under an upload's uploads/<id>/
// holds the lock of that upload's runs, as a run's failure cleanup and a
// refused version's delete do (#3137), so the delete doesn't remove what a
// run of the upload here stores, or the objects a manifest that run is about
// to write names, and no run of it starts here until the delete is done. A
// run on another host isn't under the lock; #3112 fences those.
type deleteLocks struct {
	warn     io.Writer
	deleting string
	dryNote  io.Writer         // a dry run's stdout, nil for the delete: it makes no state directory, and says so here
	noDir    bool              // a dry run's that found no state directory, and said so
	held     map[string]func() // each upload whose lock is taken, or gone on without, to its release
}

// lockDelete takes the locks of the delete of upload uploadID, and of each
// upload of nested whose objects it removes with them (deleteLocks.take). A
// run that holds one refuses the delete.
func lockDelete(warn io.Writer, uploadID string, nested ...string) (*deleteLocks, error) {
	l := &deleteLocks{warn: warn, deleting: uploadID}
	if err := l.take(append([]string{uploadID}, nested...)...); err != nil {
		l.release()
		return nil, err
	}
	return l, nil
}

// take takes the lock of the runs of each of uploads it doesn't hold yet. A
// run that holds one refuses the delete (lockedDeleteError), naming that
// upload; a lock file that can't be opened refuses it too, with the way on
// (resume.LockUnopenableError), and so does any lock it can't take
// (deleteLockRefusal). It goes on without the lock, with a warning on
// l.warn, only for an ID no run takes a lock of, as a run refuses it
// (resume.ValidateUploadID).
func (l *deleteLocks) take(uploads ...string) error {
	if l.held == nil {
		l.held = map[string]func(){}
	}
	for _, id := range uploads {
		if _, ok := l.held[id]; ok {
			continue
		}
		lock, err := l.lock(id)
		if err = deleteLockRefusal(l.warn, l.deleting, id, err); err != nil {
			return err
		}
		l.held[id] = func() { _ = lock.Release() }
	}
	return nil
}

// lock takes the lock of upload id's runs, as the delete does
// (resume.LockUpload), or, for a dry run, without making the state
// directory (#3155 review, round 8). A dry run that finds none says on
// l.dryNote, once, that the delete would make it and take the lock there,
// and goes on: every run takes the lock, so no run of this user holds it.
func (l *deleteLocks) lock(id string) (*resume.UploadLock, error) {
	if l.dryNote == nil {
		return resume.LockUpload(id)
	}
	lock, err := resume.LockUploadExisting(id)
	var missing *resume.NoStateDirError
	if !errors.As(err, &missing) {
		return lock, err
	}
	if !l.noDir {
		_, _ = fmt.Fprintf(l.dryNote, "ℹ️  No run holds the lock of upload %s on this machine: %s doesn't exist, and the "+
			"delete would create it and take the lock there\n", id, missing.Dir)
	}
	l.noDir = true
	return nil, nil
}

// release releases each lock l holds. It is safe on a nil l.
func (l *deleteLocks) release() {
	if l == nil {
		return
	}
	for _, r := range l.held {
		r()
	}
	l.held = nil
}

// deleteLockRefusal is what err, the error of taking the lock of upload
// id's runs (resume.LockUpload), does to the delete of upload deleting: nil,
// to go on, or its refusal.
//
// #3155 review, rounds 7 and 8: a delete takes the lock, or is refused, as
// every run does. A lock it can't take (resume.ErrLockUnwritable), as in a
// state directory this user can't search or write, or with no home
// directory, can't tell whether a run holds it, as one another user
// started. It goes on without the lock only for an ID no run takes a lock
// of, as a run refuses it (resume.ErrInvalidUploadID), with a warning on
// warn.
func deleteLockRefusal(warn io.Writer, deleting, id string, err error) error {
	of := "it"
	if id != deleting {
		of = "upload " + id + ", which it deletes with it"
	}
	var held *resume.UploadLockedError
	var unopenable *resume.LockUnopenableError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &held):
		return &lockedDeleteError{deleting: deleting, held: held}
	case errors.Is(err, resume.ErrInvalidUploadID):
		_, _ = fmt.Fprintf(warn, "⚠️  The delete of upload %s goes on without the lock of the runs of %s on this "+
			"machine: no run takes a lock of that ID, as a run refuses it (%v)\n", deleting, of, err)
		return nil
	case errors.As(err, &unopenable):
		return fmt.Errorf("refusing to delete upload %s, so nothing was deleted: %w", deleting, err)
	}
	return fmt.Errorf("refusing to delete upload %s, so nothing was deleted: the lock of the runs of %s on this "+
		"machine can't be taken, so whether one is going can't be told: %w. Check that no cargoship process of upload "+
		"%s is running, as any user, and run the delete again once that is fixed", deleting, of, err, id)
}

// deleteLocked is the refusal a dry run of upload uploadID's delete says the
// delete would get for the locks it takes, its own and those of nested: it
// takes each as the delete does (deleteLocks.take), and releases it at once,
// so it reaches the delete's verdict by construction (#3155 review, round
// 7). Round 4 had it only look at each, which found no lock file through a
// state directory that is a symbolic link to nothing, where the delete is
// refused. Round 8: it makes no state directory (deleteLocks.lock), and
// says on stdout, where it finds none, that the delete would make it. The
// delete's warnings it doesn't say, as before.
func deleteLocked(uploadID string, nested ...string) error {
	l := &deleteLocks{warn: io.Discard, dryNote: termsafe.Stdout(), deleting: uploadID}
	err := l.take(append([]string{uploadID}, nested...)...)
	l.release()
	return err
}

// nestedLocks is the ID of each upload stored in a root of touched, the
// nested roots whose objects a delete removes, which it takes the lock of
// with its own when allowed (--allow-nested-uploads): without it, a delete
// that touches one is refused.
func nestedLocks(allowed bool, touched nestedTouched) []string {
	if !allowed {
		return nil
	}
	ids := make([]string, 0, len(touched.roots))
	for _, r := range touched.roots {
		ids = append(ids, path.Base(strings.TrimSuffix(r.root, "/")))
	}
	return ids
}

// lockedDeleteError is a delete of upload deleting refused as a run on this
// machine of an upload whose objects it removes, its own or a nested one,
// holds the lock of its runs (#3155 review, rounds 3 and 4). It unwraps to
// the lock's *resume.UploadLockedError.
type lockedDeleteError struct {
	deleting string
	held     *resume.UploadLockedError
}

// Error names the upload, the run's process and host, as its lock file
// records them, and the way on.
func (e *lockedDeleteError) Error() string {
	of := "it"
	if e.held.UploadID != e.deleting {
		of = "upload " + e.held.UploadID + ", stored in a root nested in its own, which it deletes with it,"
	}
	return fmt.Sprintf("refusing to delete upload %s, so nothing was deleted: a run of %s on this machine is going, as "+
		"%s holds the lock of its runs, %s, and what this delete removes is what that run stores, or what the manifest "+
		"it writes names (#3137). Let that run finish, or stop it, and run the delete's dry run again. %s", e.deleting,
		of, e.held.Holder(), e.held.Path, e.held.StaleLock())
}

// Unwrap returns the lock's refusal.
func (e *lockedDeleteError) Unwrap() error { return e.held }

// deleteKeyBatches deletes keys with manifest.DeleteConfirmed, and returns
// the keys it confirmed deleted, in order, and the per-key errors: those the
// answers listed, and a manifest.NotConfirmed one for each key it couldn't
// confirm. A request that fails outright stops it with err. progress, when
// set, is called after each batch with offset plus the count confirmed so far.
func deleteKeyBatches(ctx context.Context, client s3DeleteObjectsAPI, bucket string, keys []string, offset int,
	progress func(int)) (confirmed []string, failed []types.Error, err error) {
	var report func(int)
	if progress != nil {
		report = func(n int) { progress(offset + n) }
	}
	return manifest.DeleteConfirmed(ctx, client, bucket, keys, report)
}

// s3DeleteObjectsAPI is the DeleteObjects call, and the HEAD by which
// deleteKeyBatches checks a key its answer doesn't confirm; *s3.Client
// satisfies it.
type s3DeleteObjectsAPI = manifest.DeleteAPI

// uploadObjectKeys returns the S3 keys of the data objects an upload stored: the
// chunk objects for a chunked upload, or one object per file for a DIRECT upload
// (len(Chunks)==0), where there are no shards/chunks. It de-duplicates and drops
// empty keys (dedup duplicates reference the original's key). It does NOT include
// the manifest object(s). Enumerating direct-upload file keys is what keeps
// `delete` from orphaning a direct upload's objects (#487).
//
// Keys are resolved at readPrefix, the prefix the manifest was read from, as
// restore resolves them (#906, #1023). Manifest keys are prefix-relative;
// deleting them raw missed every chunk of an upload under a prefix while
// reporting them deleted, and could delete an unrelated object at the bucket
// root with the same key. Resolving them against the prefix recorded in the
// manifest made a delete of a copy at a new prefix remove the ORIGINAL's objects.
//
// #2126: then the copy of each direct file a resume kept where a direct upload
// before #2052 stored it, under the prefix as path.Join cleaned it
// (uploadCleanedCopies). The manifest records the file as typed, so nothing
// named the copy, and a delete left it, billed.
func uploadObjectKeys(m *manifest.Manifest, readPrefix string) []string {
	var keys []string
	for _, g := range uploadObjectKeyGroups(m, readPrefix) {
		keys = append(keys, g...)
	}
	return append(keys, slices.Sorted(maps.Keys(uploadCleanedCopies(m, readPrefix)))...)
}

// uploadCleanedCopies maps the manifest.CleanedCopyKey of each of m's direct
// files, read from readPrefix, to whether that key is in an upload root below
// the upload's own there (#2126): where a direct upload before #2052 stored
// the file, and a resume with #2052 kept that run's copy of it, which a store
// can hold as one object with the file (#2125). A key that is one of m's
// objects' own is no copy. A delete removes every file of the upload, so it
// deletes their copies too, as objects at a prior key: only when no upload's
// manifest is stored in a root the copy is in (uploadPriorKeys, #2088 review
// H1), and never a nested one (uploadOwnObjectKeys, #2125 review B1′).
func uploadCleanedCopies(m *manifest.Manifest, readPrefix string) map[string]bool {
	if len(m.Chunks) > 0 {
		return nil
	}
	groups := uploadObjectKeyGroups(m, readPrefix)
	own := map[string]bool{}
	for _, g := range groups {
		for _, k := range g {
			own[k] = true
		}
	}
	copies := map[string]bool{}
	for _, g := range groups {
		if c, nested, ok := manifest.CleanedCopyKey(readPrefix, g[0]); ok && !own[c] {
			copies[c] = nested
		}
	}
	return copies
}

// uploadObjectKeyGroups is uploadObjectKeys with each data object's keys
// grouped: its key, then the other keys it may be stored at (#1117, #1637). A
// key appears in one group only.
func uploadObjectKeyGroups(m *manifest.Manifest, readPrefix string) [][]string {
	at := manifest.NewObjectKeys(m, readPrefix)
	var keys []string
	if len(m.Chunks) == 0 {
		for i := range m.Files {
			keys = append(keys, resolveAt(at, m.Files[i].S3Key))
		}
	} else {
		for i := range m.Chunks {
			keys = append(keys, resolveAt(at, m.Chunks[i].S3Key))
		}
	}
	seen := make(map[string]bool, len(keys))
	add := func(g []string, k string) []string {
		if k == "" || seen[k] {
			return g
		}
		seen[k] = true
		return append(g, k)
	}
	var groups [][]string
	for _, key := range keys {
		g := add(nil, key)
		if g == nil {
			continue
		}
		// #1117: a pre-#1012 sync to "s3://b/p/" stored the chunks at
		// "p//uploads/…", where restore also reads them (#1113). Delete that
		// form too, or the chunks are left behind, unreferenced and billed.
		// A direct upload was never stored there.
		if legacy, ok := manifest.LegacySlashedKey(readPrefix, key); ok && len(m.Chunks) > 0 {
			g = add(g, legacy)
		}
		// #1637: a balance before #1637 may have stored the chunk where that
		// resolution named it, where restore also reads it.
		if prior, ok := at.PriorObjectKey(key); ok {
			g = add(g, prior)
		}
		// #2141: an upload held rooted has an object at the other spelling
		// of its key when a release since v0.44.0 stored it, as a resume of
		// such an upload stores the chunks it makes. Only one in the upload's
		// own roots: one in the prefix path.Join cleaned is another dataset's
		// root, and is deleted only as at a prior key (uploadPriorKeys).
		if twin, ok := at.RootedTwin(key); ok && isOwnObject(readPrefix, m, twin) {
			g = add(g, twin)
		}
		groups = append(groups, g)
	}
	return groups
}

// uploadPriorKeys maps the PriorObjectKey in each of m's uploadObjectKeyGroups
// to the group's other keys, where the object is when it is not there (#1637).
//
// #2088 review, H1: and each key in the prefix as path.Join cleaned it, where
// a direct upload before #2052 stored its files (ObjectKeys.InCleanedPrefix),
// to the group's other keys, which a direct file has none of. Its root is in
// another dataset's uploads/ tree, so its object, as one at a prior key, is
// deleted only when no upload is stored in that root (deletablePriors). So is
// each of m's uploadCleanedCopies, which has no other key either (#2126).
func uploadPriorKeys(m *manifest.Manifest, readPrefix string) map[string][]string {
	at := manifest.NewObjectKeys(m, readPrefix)
	priors := map[string][]string{}
	for _, g := range uploadObjectKeyGroups(m, readPrefix) {
		if prior, ok := at.PriorObjectKey(g[0]); ok && slices.Contains(g, prior) {
			priors[prior] = slices.DeleteFunc(slices.Clone(g), func(k string) bool { return k == prior })
		}
		if at.InCleanedPrefix(g[0]) {
			priors[g[0]] = slices.Clone(g[1:])
		}
	}
	for c := range uploadCleanedCopies(m, readPrefix) {
		priors[c] = nil
	}
	return priors
}

// uploadOwnObjectKeys returns each key of m's uploadObjectKeyGroups in the
// prefix as path.Join cleaned it that is shaped like an upload's own object, a
// chunk's or a manifest's (ObjectKeys.OwnObjectInCleanedPrefix, #2088 review
// R2). deletablePriors keeps them, whatever their root holds: one may be the
// object of an upload stored there that has no manifest yet (#1691). So it
// keeps each of m's uploadCleanedCopies in an upload root below the upload's
// own there, which may be another upload's (#2125 review B1′).
func uploadOwnObjectKeys(m *manifest.Manifest, readPrefix string) map[string]bool {
	at := manifest.NewObjectKeys(m, readPrefix)
	own := map[string]bool{}
	for _, g := range uploadObjectKeyGroups(m, readPrefix) {
		if at.OwnObjectInCleanedPrefix(g[0]) {
			own[g[0]] = true
		}
	}
	for c, nested := range uploadCleanedCopies(m, readPrefix) {
		if nested {
			own[c] = true
		}
	}
	return own
}

// deletablePriors splits keys into those delete or prune may remove and the
// prior keys among them it keeps (#1637). priors maps each prior key to the
// object's other keys: its key, and its pre-#1012 twin. The object at a prior
// key may be another upload's, such as the same upload's copy at the bucket
// root, which stores its objects at exactly those keys, so a prior key is
// kept:
//   - when the object is at any of its other keys (present), so the one at
//     the prior key is another;
//   - when the prior key is in the root of an upload stored there
//     (manifest.StoredUploads). A delete that failed partway has removed the
//     objects at their keys, so the first check alone would let its re-run
//     delete the copy's objects.
//
// A direct file's key in the prefix as path.Join cleaned it (#2088 review,
// H1; uploadPriorKeys) has no other key, so the second check alone keeps it.
// One of own, such a key shaped like an upload's chunk or manifest (#2088
// review, R2; uploadOwnObjectKeys), is kept whatever its root holds.
//
// A root that can't be listed is an error: nothing is deleted.
func deletablePriors(ctx context.Context, stored *manifest.StoredUploads, keys []string, priors map[string][]string,
	own map[string]bool, present existingSet) (deletable, kept []string, err error) {
	deletable = make([]string, 0, len(keys))
	for _, k := range keys {
		if own[k] {
			kept = append(kept, k)
			continue
		}
		others, ok := priors[k]
		if !ok {
			deletable = append(deletable, k)
			continue
		}
		if len(present.only(others)) > 0 {
			kept = append(kept, k)
			continue
		}
		root, err := stored.Holding(ctx, k)
		if err != nil {
			return nil, nil, fmt.Errorf("check whether another upload stores %s: %w", k, err)
		}
		if root != "" {
			kept = append(kept, k)
			continue
		}
		deletable = append(deletable, k)
	}
	return deletable, kept, nil
}

// printKeptMergedFiles says which of kept, the objects at an earlier
// release's keys delete or prune keeps, are files of the uploads a prune
// before v0.52.0 merged into a version it compacted, the dataset's root or a
// version between (merged, manifest.ObjectKeys.CompactedRootFile, #2689), and
// why it keeps them, and returns the rest of kept. #2689 review round 4: they
// were said as objects another upload, such as a copy at the bucket root,
// may store at those keys. #2988 review, round 5: its line is marked ⚠️, as
// each may be the upload's own, kept and billed when it is gone, and the
// advice on a left reservation stops at a marked line.
func printKeptMergedFiles(w io.Writer, bucket, prefix string, kept []string, merged func(string) bool) (rest []string) {
	var files, ids []string
	tree := manifest.UploadsPrefix(manifest.CleanedPrefix(prefix))
	for _, k := range kept {
		if !merged(k) {
			rest = append(rest, k)
			continue
		}
		files = append(files, k)
		if id, _, ok := manifest.UploadIDFromKey(tree, strings.TrimPrefix(k, "/")); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if n := len(files); n > 0 {
		// In order, whatever order the manifest lists its files in.
		slices.Sort(files)
		slices.Sort(ids)
		of := ""
		if len(ids) > 0 {
			of = fmt.Sprintf(" of %s %s", plural(len(ids), "upload", "uploads"), linesFor(w, ids)) // #3054
		}
		_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d %s%s, which a prune before v0.52.0 merged into a version it "+
			"compacted, where a direct upload before v0.52.0 stored them, under the prefix with its // or . or .. "+
			"collapsed; not deleted, since a manifest under the prefix as typed can name them too, so each may be "+
			"another dataset's\n", n, plural(n, "file", "files"), of)
		listObjectURLs(w, bucket, files)
	}
	return rest
}

// printKeptPriors says which objects at an earlier release's keys (#1637,
// #2088 review H1) delete or prune keeps, because they may be another upload's.
// #2988 review, round 5: its line is marked ⚠️, as they may be this one's.
func printKeptPriors(w io.Writer, kept []string) {
	if len(kept) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d object(s) at the keys an earlier release read or stored these objects at; "+
		"not deleted, they may be another upload's (one stored at those keys, such as a copy at the bucket root)\n", len(kept))
	for i, k := range kept {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(kept)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - %s\n", termsafe.LineFor(w, k)) // #2879: a row each
	}
}

// printCleanedCopies says which of deleting, what delete or prune is to
// delete, are copies (#2126) of the files it deletes, copies maps each to whether it
// is nested (uploadCleanedCopies, manifest.PrunePlan.PrunableCleanedCopies),
// and which of kept, the objects at an earlier release's keys it keeps, are,
// and why it keeps them; then the rest of kept, as printKeptPriors does. with
// is what the copies go with ("it", the upload, or "them", the pruned
// versions), and whose the upload whose root a nested one is below. #2988
// review, round 5: each Kept: line is marked ⚠️, as each copy may be one of
// the upload's.
func printCleanedCopies(w io.Writer, bucket string, copies map[string]bool, deleting, kept []string, with, whose string) {
	var deleted, nested, held, rest []string
	for _, k := range deleting {
		if _, ok := copies[k]; ok {
			deleted = append(deleted, k)
		}
	}
	for _, k := range kept {
		switch n, ok := copies[k]; {
		case !ok:
			rest = append(rest, k)
		case n:
			nested = append(nested, k)
		default:
			held = append(held, k)
		}
	}
	list := func(keys []string) {
		for i, k := range keys {
			if i == 10 {
				_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(keys)-10)
				break
			}
			_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, termsafe.LineFor(w, k))
		}
	}
	// #2147 review, nit: deleting is said before the deletes, and in a dry
	// run, so as what is to go.
	if n := len(deleted); n > 0 {
		_, _ = fmt.Fprintf(w, "   Copies:           %d %s of the files where a direct upload before v0.52.0 stored them, under the prefix "+
			"with its // or . or .. collapsed, which a resume kept; to be deleted with %s\n", n, plural(n, "copy", "copies"), with)
		list(deleted)
	}
	if n := len(nested); n > 0 {
		_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d %s of the files there, each in an upload root below %s, so it may be "+
			"another upload's: one stored at a prefix inside the files/ folder, with its manifest under another spelling of "+
			"that prefix, which S3 keys apart. Or it is a copy of a file of %s, from under a source directory named "+
			"uploads/, as in wp-content/uploads/2024/05/: if no upload is stored at that prefix, you can delete it\n",
			n, plural(n, "copy", "copies"), whose, whose)
		list(nested)
	}
	if n := len(held); n > 0 {
		_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d %s of the files there; not deleted, since an upload's manifest is stored in an "+
			"upload root each is in, so it may be that upload's\n", n, plural(n, "copy", "copies"))
		list(held)
	}
	printKeptPriors(w, rest)
}

// resolveAt resolves an entry's object key with at, where the manifest's
// objects are; an empty key stays empty.
func resolveAt(at *manifest.ObjectKeys, key string) string {
	if key == "" {
		return ""
	}
	return at.Key(key)
}

// missingDataObjects counts the data objects of m that are at none of their
// keys in present (#1310): the manifest names them, but they are already
// gone. With roots, the roots a delete of a partial manifest's upload lists
// whole, present being what it listed, it counts only those with a key
// under one of them, and returns how many have none, outside, which aren't
// looked for: a copy's partial manifest names the original's, and each was
// counted gone (#2567 review, I1).
func missingDataObjects(m *manifest.Manifest, readPrefix string, present existingSet, roots []string) (gone, outside int) {
	for _, g := range uploadObjectKeyGroups(m, readPrefix) {
		switch {
		case roots != nil && len(underRoots(g, roots)) == 0:
			outside++
		case len(present.only(g)) == 0:
			gone++
		}
	}
	return gone, outside
}

// existingSet maps the key of each object that exists to its size.
type existingSet map[string]int64

// only returns the keys that exist, in order.
func (s existingSet) only(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, ok := s[k]; ok {
			out = append(out, k)
		}
	}
	return out
}

// total returns the size of the keys that exist.
func (s existingSet) total(keys []string) int64 {
	var n int64
	for _, k := range keys {
		n += s[k]
	}
	return n
}

// s3ListObjectsAPI is the ListObjectsV2 call; *s3.Client satisfies it.
type s3ListObjectsAPI interface {
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// existingObjects returns which of keys exist in bucket, with their sizes
// (#1310). A key inside an upload under prefix (<prefix>/uploads/<id>/, or the
// legacy form) is looked for in one LIST of that upload's objects, so an
// upload's keys cost a LIST request per 1,000 objects, not a request each. So
// is a chunk's prior key (#1637), one of priors' keys (uploadPriorKeys), in
// the root its chunks share (chunkRootOf): inside another upload root, or in
// a bucket named "uploads", "<prefix>/<id>/". So is one in an upload's
// files/ root under the prefix as path.Join cleaned it (cleanedFilesRootOf):
// a direct file a release before #2052 stored there (#2088), or a copy of
// one a resume kept (#2126), in one LIST of that root. Any other key is
// looked for by a LIST with the key as its prefix, even one named like a
// chunk, such as a direct upload's file before v0.31.0, which would
// otherwise page through its whole directory (#1691). Listing needs
// s3:ListBucket, as delete's guard already does; a HEAD of a missing key
// without it returns 403, not 404.
//
// listed is every object those upload LISTs found, named in keys or not, so
// delete can see what else is under the upload (#1432).
func existingObjects(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keys []string,
	priors map[string][]string) (found, listed existingSet, err error) {
	return existingObjectsIn(ctx, client, bucket, prefix, keys, priors, nil)
}

// existingObjectsIn is existingObjects that also lists each of whole, roots
// each ending in "/", in one LIST of its objects, and looks for a key under
// one there: the rooted roots of an upload held rooted (#2141), which listed
// holds every object of, as it holds those of its roots under prefix.
func existingObjectsIn(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keys []string,
	priors map[string][]string, whole []string) (found, listed existingSet, err error) {
	want := make(map[string]bool, len(keys))
	roots := make(map[string]bool)
	var rootOrder, loose []string
	for _, r := range whole {
		if !roots[r] {
			roots[r] = true
			rootOrder = append(rootOrder, r)
		}
	}
	for _, k := range keys {
		if want[k] {
			continue
		}
		want[k] = true
		root, ok := uploadRootOf(prefix, k)
		for _, r := range whole {
			if !ok && strings.HasPrefix(k, r) {
				root, ok = r, true
			}
		}
		if _, prior := priors[k]; !ok && prior {
			if root, ok = chunkRootOf(k); !ok {
				root, ok = cleanedFilesRootOf(prefix, k)
			}
		}
		switch {
		case !ok:
			loose = append(loose, k)
		case !roots[root]:
			roots[root] = true
			rootOrder = append(rootOrder, root)
		}
	}
	found, listed = make(existingSet), make(existingSet)
	for _, root := range rootOrder {
		p := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				k := aws.ToString(o.Key)
				listed[k] = aws.ToInt64(o.Size)
				if want[k] {
					found[k] = aws.ToInt64(o.Size)
				}
			}
		}
	}
	for _, k := range loose {
		// The key itself sorts first among the keys it prefixes.
		out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(k), MaxKeys: aws.Int32(1)})
		if err != nil {
			return nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, k, err)
		}
		if len(out.Contents) > 0 && aws.ToString(out.Contents[0].Key) == k {
			found[k] = aws.ToInt64(out.Contents[0].Size)
		}
	}
	return found, listed, nil
}

// printKept says which objects under upload uploadID's own prefix delete
// keeps because another upload names them (#1432), and which uploads do. Its
// line isn't marked ⚠️ (#2988 review, round 5): they are those uploads', and
// their records count them.
func printKept(uploadID string, kept, by []string) {
	if len(kept) == 0 {
		return
	}
	termsafe.Printf("   Kept:             %d object(s) under uploads/%s/ that other uploads name (%s); not deleted, "+
		"they are those uploads' data\n", len(kept), uploadID, linesFor(termsafe.Stdout(), by)) // #3054
	for i, k := range kept {
		if i == 10 {
			termsafe.Printf("     ... and %d more\n", len(kept)-10)
			break
		}
		termsafe.Printf("     - %s\n", termsafe.LineFor(termsafe.Stdout(), k))
	}
}

// printKeptAt is printKept on w of kept, the objects under root in bucket, an
// interrupted upload's files/ root under the prefix as path.Join cleaned it,
// that its partial manifest doesn't name and other uploads do, by (the #2572
// review, N2): they were said to be under its uploads/<id>/.
func printKeptAt(w io.Writer, bucket, root string, kept, by []string) {
	if len(kept) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "   Kept:             %d object(s) under s3://%s/%s that other uploads name (%s); not deleted, "+
		"they are those uploads' data\n", len(kept), bucket, root, linesFor(w, by)) // #3054
	listObjectURLs(w, bucket, kept)
}

// listObjectURLs lists on w up to ten of keys, in bucket, as the plan's lines do.
func listObjectURLs(w io.Writer, bucket string, keys []string) {
	for i, k := range keys {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(keys)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, termsafe.LineFor(w, k)) // #2879: a row each
	}
}

// containment is where the data objects a final manifest names are, which
// delete judges before it plans anything (#2653). A manifest's keys are
// whatever its writer wrote, and one planted by anyone who may PutObject
// under the prefix named other objects of the bucket, which the operator's
// delete then removed. Each object is placed by its key, its first;
// its other keys (uploadObjectKeyGroups) and the copy of a direct file a
// resume kept (uploadCleanedCopies) go with it, as each is derived from it
// and guarded as before (deletablePriors), but one that is outside the
// roots it is placed in (derived).
type containment struct {
	// own are the keys of the objects in the upload's own roots: its
	// uploads/<id>/, current and pre-#1012 (uploadRoots), for one held
	// rooted those under /p/ (rootedDelete), and those under the prefix as
	// path.Join cleaned it (cleanedUploadRoots). Delete takes them.
	own []string
	// merged are the objects in the uploads/<id>/ of another upload of the
	// prefix, but its manifests: where a version prune compacted names its
	// former ancestors' chunks and files (#1022, manifest.MergeChain).
	// Delete takes one only when that upload is gone (judgeOutside).
	merged [][]string
	// outside are the others: an object in no upload's root, as a direct
	// upload before v0.31.0 stored each file at <prefix>/<path>, or another
	// upload's manifest object, which no manifest names. Delete takes them
	// only with --allow-outside-objects.
	outside [][]string
	// derived are the other keys of an object in the upload's own roots
	// that aren't in them, and of an object in another upload's root
	// (merged) that are in no upload root of the prefix, as typed or as
	// path.Join cleaned it (#2653 review round 4, finding 5): a chunk's
	// PriorObjectKey, which a manifest's recorded prefix and bucket place,
	// so a planted one places it at any object of the bucket shaped like a
	// chunk balance made. Delete takes one only with --allow-outside-objects
	// (derivedRefusal), which judges it once the delete has listed what is
	// stored: one that isn't, or that deletablePriors keeps, doesn't refuse
	// the delete, so an upload whose objects are at their keys deletes as
	// before.
	derived map[string]bool
	// rooted are the keys of the objects outside the upload's own roots, in
	// no uploads/ tree of the prefix, in an upload root, uploads/<id>/,
	// which holds no manifest (judgeOutside), each with that root: kept
	// whatever the flags, and listed, as keepRooted keeps a derived key in
	// one (the #2781 review, round 1).
	rooted map[string]string
	// kept are the keys of the objects outside the upload's own roots that
	// deletablePriors keeps whatever their root holds (uploadOwnObjectKeys):
	// those under the prefix as path.Join cleaned it that are shaped like an
	// upload's own object (#2088 review, R2), and the files of the uploads a
	// prune before v0.52.0 merged into this version, read where those
	// uploads stored them (manifest.ObjectKeys.CompactedRootFile, #2689).
	// Delete never deletes them, whatever the flags, so they refuse nothing,
	// and the plan says it keeps them (#2663 review, B8). They were refused
	// as outside, so the delete of a version such a prune compacted refused
	// what v0.54.0 deleted.
	kept []string
}

// containedKeys returns the containment of the data objects of m, read
// under prefix as upload uploadID.
//
// #2653 review round 4, finding 5: each key of an object is placed by where
// it is, not by the object's first key alone. An object's other keys follow
// from its first (uploadObjectKeyGroups), all but a chunk's PriorObjectKey
// in the same root: that one the recorded prefix and bucket place, as
// "p/<id>/shard-0/chunk-rebalance-0.tar.zst" for a manifest under p that
// records the bucket "uploads", and deletablePriors deleted it when no
// upload's manifest is in a root it's in, as none is there. So another key
// of an object in the upload's own roots that isn't in them, or of a merged
// object that is in no upload root of the prefix, is derived.
func containedKeys(m *manifest.Manifest, prefix, uploadID string, rooted *rootedDelete) containment {
	ownRoots := slices.Concat(rooted.sweepRoots(prefix, uploadID), rooted.listed(), cleanedUploadRoots(prefix, uploadID, rooted))
	trees := uploadTrees(prefix, uploadID, rooted)
	copies := uploadCleanedCopies(m, prefix)
	inTree := func(k string, cleaned bool) bool {
		_, _, name, in := treeRootOf(trees, k)
		if !in && cleaned {
			_, name, in = cleanedTreeRootOf(prefix, k)
		}
		return in && !manifest.IsManifestObjectName(name)
	}
	isOwn := func(k string) bool { return placeKey(ownRoots, trees, k).own } // #2735: as prune places it
	keep := uploadOwnObjectKeys(m, prefix)
	c := containment{derived: map[string]bool{}}
	var ownCopies []string
	for _, g := range uploadObjectKeyGroups(m, prefix) {
		cp, _, ok := manifest.CleanedCopyKey(prefix, g[0])
		_, copied := copies[cp]
		copied = ok && copied
		if isOwn(g[0]) {
			c.own = append(c.own, g...)
			for _, k := range g[1:] {
				if !isOwn(k) {
					c.derived[k] = true
				}
			}
			if copied {
				ownCopies = append(ownCopies, cp)
			}
			continue
		}
		if !copied && !slices.ContainsFunc(g, func(k string) bool { return !keep[k] }) {
			c.kept = append(c.kept, g...)
			continue
		}
		if copied {
			g = append(slices.Clip(g), cp)
		}
		if inTree(g[0], false) {
			// The copy of a direct file a resume kept is in its upload's
			// root under the prefix cleaned (cleanedTreeRootOf), where live
			// looks for that upload's manifest under the prefix as typed.
			for _, k := range g[1:] {
				if !isOwn(k) && !inTree(k, true) {
					c.derived[k] = true
				}
			}
			c.merged = append(c.merged, g)
		} else {
			c.outside = append(c.outside, g)
		}
	}
	slices.Sort(ownCopies)
	c.own = append(c.own, slices.Compact(ownCopies)...)
	return c
}

// derivedRefusal is the refusal of the delete of upload uploadID when keys,
// the objects it is to delete, hold one of c.derived and allowOutside is
// false; nil otherwise (#2653 review round 4, finding 5). keys are those
// that are stored, less those deletablePriors keeps, so only an object the
// delete would remove refuses it.
func (c containment) derivedRefusal(bucket, uploadID string, keys []string, allowOutside bool) error {
	if allowOutside || len(c.derived) == 0 {
		return nil
	}
	var found []string
	for _, k := range keys {
		if c.derived[k] {
			found = append(found, k)
		}
	}
	if len(found) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to delete upload %s, so nothing was deleted, its manifest neither: %d object(s) it would "+
		"delete are at the key an earlier release stored a chunk the manifest names at, outside every root this upload, "+
		"or a version prune deleted, stores its objects in, and in no upload root. A balance --execute from v0.42.0 "+
		"until #1637 stored the chunks it made so in a bucket named \"uploads\", and a manifest planted under the prefix "+
		"places that key by the prefix and bucket it records, at any object of the bucket shaped like such a chunk "+
		"(https://github.com/scttfrdmn/cargoship/issues/2653). If you have checked that the manifest is genuine, "+
		"--allow-outside-objects deletes them with the upload. Under the prefix \"uploads\", where such a balance "+
		"stored them too, that key is in an upload root, uploads/<id>/, which delete leaves, flag or not, and lists as "+
		"Not deleted (#2781):", uploadID, len(found))
	for i, k := range found {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(found)-10)
			break
		}
		fmt.Fprintf(&b, "\n  - s3://%s/%s", bucket, termsafe.LineFor(termsafe.Stderr(), k)) // #3054: a row each
	}
	return errors.New(b.String())
}

// keepRooted returns keys, the objects delete is to remove, less those of
// c.derived in an upload root (uploadRootIn), and those: kept, whatever the
// flags, and refusing nothing (#2781). A planted manifest that records the
// bucket "uploads" places a chunk's prior key at any key shaped like one a
// balance before #1637 made, as in the root of a version of the dataset one
// level up that a prune compacted, whose manifest is gone and whose data
// the compaction still reads there. Nothing here tells that apart from such
// a balance's chunk, so neither is deleted, as prune deletes neither (#2769).
//
// The #2781 review, round 1: so are those of c.rooted, an object the
// manifest names in such a root, as a manifest planted under a prefix that
// ends in /uploads names one of the dataset one level up.
func (c containment) keepRooted(keys []string) (rest, kept []string) {
	rest = make([]string, 0, len(keys))
	for _, k := range keys {
		if c.rootOf(k) != "" {
			kept = append(kept, k)
			continue
		}
		rest = append(rest, k)
	}
	return rest, kept
}

// rootOf returns the upload root, other than the upload's own, that keeps
// key (keepRooted): the root a derived key is in, or that of an object of
// c.rooted; "" for none.
func (c containment) rootOf(key string) string {
	if c.derived[key] {
		return uploadRootIn(key)
	}
	return c.rooted[key]
}

// printDeleteKeptRooted says on w which objects delete keeps in an upload root
// other than the upload's own (keepRooted), in bucket, with the root each is
// in, and gives no command that removes one: each may be another dataset's
// (#2781). Any key with uploads/<segment>/ in it, whatever the segment, is
// in such a root, so the dataset named is the one each may be of (the #2781
// review, round 1).
func printDeleteKeptRooted(w io.Writer, bucket string, kept []string, rootOf func(string) string) {
	if len(kept) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️ Not deleted:      %d object(s) the manifest names, at their key or at the key a release "+
		"before #1637 read a chunk at, in an upload root other than this upload's, which holds no manifest. They are "+
		"kept, and no flag deletes them (#2781): each may be another dataset's, as a version a prune compacted still "+
		"reads its ancestors' chunks in their roots once their manifests are gone, and a balance --execute of a "+
		"release from v0.42.0 to v0.51.1 under the prefix \"uploads\" stored its chunks there too. Any key with "+
		"uploads/<segment>/ in it, whatever the segment, is in such a root. A manifest that names one may have been "+
		"planted by anyone who may write under the prefix: check who wrote it, and that no dataset at the root reads "+
		"it, then remove it by hand if it is this upload's\n", len(kept))
	for i, k := range kept {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(kept)-10)
			break
		}
		root := rootOf(k)
		dir := strings.TrimSuffix(root, "/")
		base := strings.TrimSuffix(dir[:strings.LastIndex(dir, "/")+1], "uploads/")
		in := "in"
		if !strings.HasPrefix(k, root) {
			in = "another key of an object in" // its pre-#1012 twin, say
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s: %s s3://%s/%s, which may be an upload root of the dataset at s3://%s/%s\n",
			bucket, termsafe.LineFor(w, k), in, bucket, termsafe.LineFor(w, root), bucket, termsafe.LineFor(w, base))
	}
}

// cleanedTreeRootOf returns the ID of the upload whose root under prefix as
// path.Join cleaned it (cleanedUploadRoot) key is in, and key's name in it:
// x/y/uploads/<id>/ under x//y, where a direct upload before v0.52.0 stored
// its files and that upload's manifest is under the prefix as typed.
func cleanedTreeRootOf(prefix, key string) (id, name string, ok bool) {
	c := manifest.CleanedPrefix(prefix)
	if c == "" {
		return "", "", false
	}
	id, name, ok = manifest.UploadIDFromKey(manifest.UploadsPrefix(c), key)
	if r := cleanedUploadRoot(prefix, id); !ok || r == "" || !strings.HasPrefix(key, r) {
		return "", "", false
	}
	return id, name, true
}

// uploadTrees returns the uploads/ trees the uploads of a prefix are in that
// the delete of upload uploadID lists: "<prefix>/uploads/" and its pre-#1012
// form (uploadRoots), and, for an upload held rooted, /p/uploads/
// (rootedDelete.sweepRoots, less the upload's ID). A delete of any other
// lists nothing under /p/ (rootedListingTrigger), so a role whose policy
// covers only p/* deletes as before (#2472 review).
func uploadTrees(prefix, uploadID string, rooted *rootedDelete) []string {
	var trees []string
	for _, r := range rooted.sweepRoots(prefix, uploadID) {
		if t, ok := strings.CutSuffix(r, uploadID+"/"); ok && t != "" && !slices.Contains(trees, t) {
			trees = append(trees, t)
		}
	}
	return trees
}

// treeRootOf returns the ID of the upload whose root key is in under one of
// trees (uploadTrees), that root, "<tree><id>/", and key's name in it, as
// placeKey places it (#2735).
func treeRootOf(trees []string, key string) (id, root, name string, ok bool) {
	p := placeKey(nil, trees, key)
	return p.id, p.root, p.name, p.id != ""
}

// outsideJudgment is what judgeOutside found of the objects of a
// containment that aren't in the upload's own roots.
type outsideJudgment struct {
	taken []string // the keys delete takes
	// rooted are the keys of the others in an upload root other than the
	// upload's own, uploads/<id>/, which holds no manifest, each with that
	// root, and the other keys of an object whose first key is in one:
	// kept whatever the flags, and listed (containment.keepRooted, the
	// #2781 review, round 1).
	rooted  map[string]string
	refused [][]string
	// live are the objects in the root of another upload whose manifest is
	// stored there, under any spelling of its prefix: that upload's, which
	// no other upload's delete takes, whatever the flags.
	live [][]string
	// kept are those of live with --allow-outside-objects, which delete
	// leaves in place and goes on: that flag never deletes another upload's.
	kept [][]string
	// busy are the merged objects in the root of an upload that has no
	// manifest and that a run may still be storing (rootStates.busy).
	busy [][]string
	// unjudged are the objects in the root of an upload that has no
	// manifest under the prefix, whose rooted root (rootedRootsOfRoot) S3
	// wouldn't list, so whether that upload's manifest is stored there
	// can't be told (#2663 review, finding 4); unlisted is the first such
	// listing that failed.
	unjudged [][]string
	unlisted *unlistedRootedRoot
}

// judgeOutside judges the objects of cont that aren't in the upload's own
// roots, read under prefix in bucket (#2653). One in an upload root (any
// manifest.UploadRootsOf of its keys, and its upload's root in each of the
// uploadTrees) is that upload's when its manifest is stored there: refused,
// or with allowOutside kept (outsideJudgment). Of the others, a merged
// object is taken when its root is quiet, and an outside one only with
// allowOutside; the rest are refused.
//
// A root that holds no manifest is a version's prune deleted, whose objects
// the version it compacted names (#1022), or a run's that hasn't saved its
// first manifest: a chunked run stores chunks before its first partial
// manifest (#1691), and a run that stopped before it saved any leaves them
// there (#1563). Nothing in the objects tells them apart, so a merged one is
// judged as delete judges an upload with no manifest (listOrphanState): one
// that something was written to within orphanQuietPeriod, or that holds a
// multipart upload receiving parts, may be a run still storing, and its
// objects are refused; any other's run has stopped, if it ever ran, and no
// manifest names its objects, so nothing reads them.
func judgeOutside(ctx context.Context, c outsideAPI, bucket, prefix, uploadID string, rooted *rootedDelete,
	cont containment, allowOutside bool) (outsideJudgment, error) {
	trees := uploadTrees(prefix, uploadID, rooted)
	roots := newRootStates(c, bucket)
	var j outsideJudgment
	for _, g := range cont.merged {
		live, err := roots.live(ctx, prefix, trees, g)
		if j.unlistedRooted(ctx, g, err) {
			continue
		}
		if err != nil {
			return j, err
		}
		if live {
			j.another(g, allowOutside)
			continue
		}
		busy, err := roots.busy(ctx, trees, g)
		switch {
		case err != nil:
			return j, err
		case busy:
			j.busy = append(j.busy, g)
		default:
			j.taken = append(j.taken, g...)
		}
	}
	for _, g := range cont.outside {
		live, err := roots.live(ctx, prefix, trees, g)
		switch {
		case allowOutside && j.unlistedRooted(ctx, g, err):
			continue
		case err != nil && allowOutside:
			return j, err
		case err == nil && live:
			j.another(g, allowOutside)
			continue
		}
		// #2781 review, round 1: and of the rest, each key in an upload
		// root, which holds no manifest, is kept whatever the flags, and
		// refuses nothing (keepRooted): a version a prune compacted still
		// reads its ancestors' data in their roots once their manifests are
		// gone, and a manifest planted under a prefix that ends in /uploads
		// names the data of the dataset one level up in its roots.
		rest := j.keepRooted(g)
		switch {
		case len(rest) == 0:
		case allowOutside:
			j.taken = append(j.taken, rest...)
		default:
			// Refused whatever its root holds, so one that can't be listed
			// is refused as well.
			j.refused = append(j.refused, rest)
		}
	}
	return j, nil
}

// keepRooted records in j.rooted each key of g, the keys of an object, in
// an upload root (uploadRootIn), with that root, and every key of g when
// its first is in one, with the first's root: the object may be another
// dataset's, and its other keys are where an earlier release stored it. It
// returns the rest.
func (j *outsideJudgment) keepRooted(g []string) (rest []string) {
	first := uploadRootIn(g[0])
	for _, k := range g {
		root := uploadRootIn(k)
		if root == "" {
			root = first
		}
		if root == "" {
			rest = append(rest, k)
			continue
		}
		if j.rooted == nil {
			j.rooted = map[string]string{}
		}
		j.rooted[k] = root
	}
	return rest
}

// unlistedRooted records g as unjudged, and reports true, when err, live's
// of g, is the failure of a rooted root's listing (unlistedRootedRoot),
// and ctx isn't done.
func (j *outsideJudgment) unlistedRooted(ctx context.Context, g []string, err error) bool {
	var ru *unlistedRootedRoot
	if err == nil || ctx.Err() != nil || !errors.As(err, &ru) {
		return false
	}
	j.unjudged = append(j.unjudged, g)
	if j.unlisted == nil {
		j.unlisted = ru
	}
	return true
}

// another records g, an object in the root of another upload whose
// manifest is stored there: kept with allowOutside, else refused.
func (j *outsideJudgment) another(g []string, allowOutside bool) {
	if allowOutside {
		j.kept = append(j.kept, g)
	} else {
		j.live = append(j.live, g)
	}
}

// keepNamed moves to j.kept each of j.live, an object in the root of another
// upload whose manifest is stored there, that a manifest of all, another
// upload's than uploadID's read under prefix, names (#2653 review round 5,
// B5): that upload's own, which v0.54.0 kept, deleting the rest, as a
// delete of a version prune compacted does again. One no manifest names
// stays refused: the manifest this delete reads is all that names it.
func (j *outsideJudgment) keepNamed(all []*manifest.Manifest, prefix, uploadID string) {
	var live [][]string
	for _, g := range j.live {
		if _, kept, _ := splitNamedByOthers(g, all, prefix, uploadID); len(kept) > 0 {
			j.kept = append(j.kept, g)
		} else {
			live = append(live, g)
		}
	}
	j.live = live
}

// keptKeys returns the keys of j.kept.
func (j outsideJudgment) keptKeys() map[string]bool {
	keys := map[string]bool{}
	for _, g := range j.kept {
		for _, k := range g {
			keys[k] = true
		}
	}
	return keys
}

// printKept says on w which of the objects the manifest names delete leaves
// in place (outsideJudgment.kept).
func (j outsideJudgment) printKept(w io.Writer, bucket string) {
	if len(j.kept) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️ Not deleted:      %d data object(s) the manifest names in the uploads/<id>/ of another upload, "+
		"whose manifest is stored there: that upload's, which a delete of another upload never takes (#2653)\n", len(j.kept))
	for i, g := range j.kept {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(j.kept)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, termsafe.LineFor(w, g[0]))
	}
}

// refusal is the refusal of the delete of upload uploadID that j says, or
// nil when it says none.
func (j outsideJudgment) refusal(bucket, uploadID string) error {
	if len(j.refused) == 0 && len(j.live) == 0 && len(j.busy) == 0 && len(j.unjudged) == 0 {
		return nil
	}
	var b strings.Builder
	list := func(groups [][]string) {
		for i, g := range groups {
			if i == 10 {
				fmt.Fprintf(&b, "\n  ... and %d more", len(groups)-10)
				break
			}
			fmt.Fprintf(&b, "\n  - s3://%s/%s", bucket, termsafe.LineFor(termsafe.Stderr(), g[0])) // #3054: a row each
		}
	}
	fmt.Fprintf(&b, "refusing to delete upload %s, so nothing was deleted, its manifest neither: the manifest names data "+
		"objects outside the upload's own uploads/<id>/. CargoShip has stored every upload's objects there since v0.31.0, "+
		"and a manifest planted under the prefix can name any object of the bucket "+
		"(https://github.com/scttfrdmn/cargoship/issues/2653)", uploadID)
	if n := len(j.refused); n > 0 {
		fmt.Fprintf(&b, ".\n%d of them outside every root this upload, or a version prune deleted, stores its objects in, "+
			"and in no upload root. A direct upload before v0.31.0 stored each file at <prefix>/<path>. If you have checked "+
			"that the manifest is genuine, --allow-outside-objects deletes them with the upload:", n)
		list(j.refused)
	}
	if n := len(j.live); n > 0 {
		fmt.Fprintf(&b, ".\n%d of them in the uploads/<id>/ of another upload whose manifest is stored there, under some "+
			"spelling of the prefix, and that no other manifest here names: that upload's root, which only this manifest "+
			"says they are in. --allow-outside-objects leaves them in place and deletes the rest; no flag deletes them "+
			"with this upload:", n)
		list(j.live)
	}
	if n := len(j.busy); n > 0 {
		fmt.Fprintf(&b, ".\n%d of them in the uploads/<id>/ of an upload that has no manifest, where an object was written "+
			"within the last %s or a chunk is being stored: a run may still be storing that upload, before it saves its "+
			"first manifest. No flag deletes them; run delete again once nothing has been written there for %s:",
			n, orphanQuietPeriod, orphanQuietPeriod)
		list(j.busy)
	}
	if n := len(j.unjudged); n > 0 {
		u := j.unlisted
		fmt.Fprintf(&b, ".\n%d of them in the uploads/<id>/ of an upload that has no manifest under the prefix. A release "+
			"before v0.44.0 stored the manifest of an upload to s3://%s//%s under %s instead, and the listing of "+
			"s3://%s/%s failed (%v), so whether they are that upload's can't be told. That listing is the only way "+
			"past this refusal, and a role scoped to %q needs it granted to delete a version dataset prune "+
			"compacted; no flag deletes them without it: allow s3:ListBucket on bucket %q for the prefixes %s, then "+
			"delete again:", n, bucket, u.prefix, quotedList(u.bases), bucket, u.root, u.err, u.prefix+"/*", bucket,
			quotedList(u.bases))
		list(j.unjudged)
	}
	return errors.New(b.String())
}

// quotedList is items, each quoted, joined with commas and a final "and".
func quotedList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = fmt.Sprintf("%q", s)
	}
	if len(q) < 2 {
		return strings.Join(q, "")
	}
	return strings.Join(q[:len(q)-1], ", ") + " and " + q[len(q)-1]
}

// outsideAPI is the calls judgeOutside makes; *s3.Client satisfies it.
type outsideAPI interface {
	s3ListObjectsAPI
	s3MultipartAPI
}

// rootStates says, of the upload roots asked about, whether each is live
// and whether each is busy (outsideJudgment), listing each once.
type rootStates struct {
	c       outsideAPI
	bucket  string
	seen    map[string]bool
	written map[string]bool // whether a root is busy, of those listed whole
}

// newRootStates returns rootStates that lists bucket with c.
func newRootStates(c outsideAPI, bucket string) *rootStates {
	return &rootStates{c: c, bucket: bucket, seen: map[string]bool{}, written: map[string]bool{}}
}

// live reports whether any of the upload roots the keys of g are in holds
// its upload's manifest: each of manifest.UploadRootsOf, and, for one in
// trees, the upload's root under each of trees, the other spellings of the
// prefix, where its manifest may be stored instead.
//
// #2663 review, finding 4: and, last, each of those roots' rooted roots
// (rootedRootsOfRoot), where a release before v0.44.0 stored the manifest of an
// upload to s3://b//p. An upload held rooted keeps its manifest there with
// its data under p/uploads/<id>/, so a delete that judged only the roots
// under p took that data as a pruned version's. A failed listing of one is
// a *unlistedRootedRoot: whether the upload is live can't be told without it.
//
// #2663 review round 4, finding 6: and, for one in an upload's root under the
// prefix as path.Join cleaned it (cleanedTreeRootOf), x/y/uploads/<id>/ under
// x//y, that upload's root under each of trees. A direct upload before
// v0.52.0 stored its files there and its manifest under the prefix as
// typed, x//y/uploads/<id>/, so with --allow-outside-objects a delete that
// listed only the roots of the key took a live upload's files.
func (s *rootStates) live(ctx context.Context, prefix string, trees []string, g []string) (bool, error) {
	var roots []string
	for _, k := range g {
		roots = append(roots, manifest.UploadRootsOf(k)...)
		id, _, _, ok := treeRootOf(trees, k)
		if !ok {
			id, _, ok = cleanedTreeRootOf(prefix, k)
		}
		if ok {
			for _, t := range trees {
				roots = append(roots, t+id+"/")
			}
		}
	}
	slices.Sort(roots)
	roots = slices.Compact(roots)
	var rooted []string
	for _, r := range roots {
		rooted = append(rooted, rootedRootsOfRoot(r)...)
	}
	slices.Sort(rooted)
	rooted = slices.DeleteFunc(slices.Compact(rooted), func(r string) bool { return slices.Contains(roots, r) })
	for _, r := range roots {
		live, err := s.holds(ctx, r)
		if err != nil || live {
			return live, err
		}
	}
	for _, r := range rooted {
		live, err := s.holds(ctx, r)
		if err != nil {
			return false, newUnlistedRootedRoot(r, err)
		}
		if live {
			return true, nil
		}
	}
	return false, nil
}

// rootedRootsOfRoot returns the roots a release before v0.44.0 stored the
// upload of root, an upload root under a prefix as typed, at for s3://b//p
// (rootedRootsOf): /p/uploads/<id>/ and /p//uploads/<id>/ for
// p/uploads/<id>/. It is nil for a root that is rooted itself, and for one
// at the bucket root, which no release stored that way.
func rootedRootsOfRoot(root string) []string {
	if strings.HasPrefix(root, "/") {
		return nil
	}
	base, id := path.Split(strings.TrimSuffix(root, "/"))
	prefix, ok := strings.CutSuffix(base, "uploads/")
	if !ok || id == "" {
		return nil
	}
	return rootedRootsOf(prefix, id)
}

// unlistedRootedRoot is a failed listing of root, a rooted root of an upload
// (rootedRootsOfRoot), that rootStates.live needs: prefix is the prefix the
// release that stored it was given, as typed after "s3://b//", and bases are
// the rooted uploads prefixes of it, the grant that lists them.
type unlistedRootedRoot struct {
	root, prefix string
	bases        []string
	err          error
}

// newUnlistedRootedRoot returns the unlistedRootedRoot of root's listing
// failing with err.
func newUnlistedRootedRoot(root string, err error) *unlistedRootedRoot {
	base, _ := path.Split(strings.TrimSuffix(root, "/"))
	prefix := manifest.NormalizePrefix(strings.TrimSuffix(base, "/uploads/"))
	return &unlistedRootedRoot{root: root, prefix: prefix, bases: manifest.RootedUploadsPrefixes(prefix), err: err}
}

// Error says which listing failed.
func (e *unlistedRootedRoot) Error() string { return e.err.Error() }

// Unwrap returns the listing's error.
func (e *unlistedRootedRoot) Unwrap() error { return e.err }

// busy reports whether a root of trees that a key of g is in, one with no
// manifest, may be a run's still storing it, as delete judges an upload
// with no manifest (orphanState): an object was written there within
// orphanQuietPeriod, by S3's clock, or a multipart upload there received a
// part within it. The backup a prune keeps of a manifest it compacted
// (preCompactBackupSuffix) isn't counted: no run writes one.
func (s *rootStates) busy(ctx context.Context, trees []string, g []string) (bool, error) {
	for _, k := range g {
		_, root, _, ok := treeRootOf(trees, k)
		if !ok {
			continue
		}
		busy, seen := s.written[root]
		if !seen {
			var err error
			if busy, err = s.listBusy(ctx, root); err != nil {
				return false, err
			}
			s.written[root] = busy
		}
		if busy {
			return true, nil
		}
	}
	return false, nil
}

// listBusy lists root whole, and the multipart uploads under it, for busy.
func (s *rootStates) listBusy(ctx context.Context, root string) (bool, error) {
	var now, written time.Time
	p := s3list.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(root)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("list s3://%s/%s: %w", s.bucket, root, err)
		}
		if t, ok := awsmiddleware.GetServerTime(page.ResultMetadata); ok && now.IsZero() {
			now = t
		}
		for _, o := range page.Contents {
			if lm := aws.ToTime(o.LastModified); lm.After(written) && !strings.HasSuffix(aws.ToString(o.Key), preCompactBackupSuffix) {
				written = lm
			}
		}
	}
	open, _, err := listOpenUploadsUnder(ctx, s.c, s.bucket, []string{root}, "")
	if err != nil {
		return false, err
	}
	if now.IsZero() {
		now = open.now
	}
	return !open.active.IsZero() || !written.IsZero() && now.Sub(written) < orphanQuietPeriod, nil
}

// holds lists the manifest objects directly in root, an upload root, once,
// and reports whether one is its upload's (manifest.IsManifestObjectName)
// other than the backup a prune keeps of one it compacts
// (preCompactBackupSuffix), which a version prune deleted leaves behind.
func (s *rootStates) holds(ctx context.Context, root string) (bool, error) {
	if live, ok := s.seen[root]; ok {
		return live, nil
	}
	live := false
	p := s3list.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket),
		Prefix: aws.String(root + "manifest."), Delimiter: aws.String("/")})
	for p.HasMorePages() && !live {
		page, err := p.NextPage(ctx)
		if err != nil {
			return false, fmt.Errorf("list s3://%s/%smanifest.: %w", s.bucket, root, err)
		}
		for _, o := range page.Contents {
			name := strings.TrimPrefix(aws.ToString(o.Key), root)
			live = live || manifest.IsManifestObjectName(name) && !strings.HasSuffix(name, preCompactBackupSuffix)
		}
	}
	s.seen[root] = live
	return live, nil
}

// deleteReads names the upload delete reads in a refusal of its chain.
var deleteReads = chainRole{name: "the upload this delete removes"}

// judgeDeleteTarget refuses the delete of upload m, read from src in bucket
// under prefix, when its manifest isn't one a read of it trusts (#2653),
// judged by chainJudge as balance and prune judge theirs: delete deletes the
// objects m names on its word. trust is --trust-plaintext-manifest, and
// trustKeys --trust-manifest-key. A version whose parent isn't stored, as
// one a delete --allow-dependents of its parent left, or that links into
// another dataset (manifest.ErrChainDatasetMismatch), which its refusal
// says to delete, is judged by its own data alone, with a note on warn:
// nothing reads through either, and delete takes nothing outside its own
// roots without consent (containedKeys), so it can't be had to remove
// another upload's. Any other failure of the chain's read refuses the
// delete (the #2663 review): a read that refuses a version of it, a KMS
// key S3 or KMS won't use, a throttled or failed request. A cancelled
// read is returned as it is.
func judgeDeleteTarget(ctx context.Context, warn io.Writer, s3Client *s3.Client, kmsClient *kms.Client, bucket,
	prefix string, m *manifest.Manifest, src manifest.ManifestSource, trust bool, trustKeys []string,
	allowUnreadable bool) error {
	j := newChainJudge(s3Client, kmsClient, bucket, prefix, trust, trustKeys)
	srcs := map[string]manifest.ManifestSource{m.UploadID: src}
	chain, err := j.resolve(ctx, m, srcs, nil)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return ctx.Err()
	case manifest.IsNotFound(err):
		_, _ = fmt.Fprintf(warn, "⚠️  a version the chain of upload %s builds on isn't stored (%v), so its manifest is "+
			"judged by its own data alone\n", m.UploadID, err)
		chain = []*manifest.Manifest{m}
	case errors.Is(err, manifest.ErrChainDatasetMismatch):
		// #1634 review: a version that links into another dataset is
		// read by nothing, and delete is the way to remove it.
		_, _ = fmt.Fprintf(warn, "⚠️  upload %s links into another dataset (%v), so its manifest is judged by its own "+
			"data alone\n", m.UploadID, err)
		chain = []*manifest.Manifest{m}
	case allowUnreadable:
		// #2663 review round 5, B7: consent, as for an upload whose own
		// manifest can't be read (#1714), to judge it by its own data
		// alone. Containment still applies (containedKeys).
		_, _ = fmt.Fprintf(warn, "⚠️  the version chain upload %s builds on can't be read (%v), and --allow-unreadable "+
			"is set, so its manifest is judged by its own data alone\n", m.UploadID, err)
		chain = []*manifest.Manifest{m}
	default:
		return fmt.Errorf("refusing to delete upload %s, so nothing was deleted: delete judges its manifest as a read "+
			"does, by the version chain it builds on, and that chain can't be read: %w. Fix what stops the read (the "+
			"version's manifest, a role that may read it or use its KMS key) and retry, or, if what it builds on is "+
			"lost, --allow-unreadable deletes it judged by its own data alone, from its own roots", m.UploadID, err)
	}
	// #2663 review round 5, B6: a version read sealed whose content records
	// no manifest encryption, which CargoShip never seals, is a plant, and
	// delete is the way to remove one: --trust-plaintext-manifest lets it
	// past that refusal, with a note, and the chain is judged by the guard
	// alone. Containment still applies, so only its own roots go.
	judge := func() error {
		_, err := j.judge(ctx, warn, chain, srcs, deleteReads)
		return err
	}
	if err := refuseUnclaimedSeal(chain, srcs, deleteReads); err != nil && trust {
		_, _ = fmt.Fprintf(warn, "⚠️  trusted on request: %v\n", err)
		judge = func() error { return j.guardOnly(ctx, warn, chain, srcs) }
	}
	if err := judge(); err != nil {
		// A refusal of a sealed manifest's key names the keys to trust.
		hint := "; if you know it is genuine, --trust-plaintext-manifest deletes it"
		if errors.Is(err, manifest.ErrManifestKeyNotTrusted) {
			hint = ""
		}
		return fmt.Errorf("refusing to delete upload %s, so nothing was deleted: delete removes the objects its "+
			"manifest names on the manifest's word, and it isn't one a read trusts. Find out where it came from first "+
			"(https://cargoship.app/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)%s: %w",
			m.UploadID, hint, err)
	}
	return nil
}

// guardOnly is the second step of chainJudge.judge alone, the guard's
// CheckChain of chain, newest first, each version read from its object in
// srcs, printing each of its notes to warn once: for a delete that
// --trust-plaintext-manifest let past refuseUnclaimedSeal (#2663 review
// round 5, B6).
func (j *chainJudge) guardOnly(ctx context.Context, warn io.Writer, chain []*manifest.Manifest,
	srcs map[string]manifest.ManifestSource) error {
	g := manifest.NewManifestStorageGuard(j.s3, j.bucket, j.prefix, chain[0].UploadID).
		Chain(manifest.NewReadChain(j.prefix, chain, srcs)).Trust(j.trust).TrustKeys(j.trustKeys)
	if j.kms != nil {
		g.AliasResolver(j.kms)
	}
	if err := g.CheckChain(ctx); err != nil {
		return err
	}
	for _, n := range g.Notes() {
		if !j.said[n] {
			j.said[n] = true
			_, _ = fmt.Fprintf(warn, "⚠️  %s\n", n)
		}
	}
	return nil
}

// uploadRoots returns the key prefixes upload uploadID's objects live in under
// prefix: "<prefix>/uploads/<id>/", then its pre-#1012 form.
func uploadRoots(prefix, uploadID string) []string {
	lps := manifest.UploadsPrefixes(prefix)
	roots := make([]string, len(lps))
	for i, lp := range lps {
		roots[i] = lp + uploadID + "/"
	}
	return roots
}

// unlistedObjects returns, sorted, the objects in listed that are under upload
// uploadID's own roots (uploadRoots) but not in keys (#1432): a partial
// manifest a failed DeleteObject left behind, the chunks of an interrupted
// run. Deleting only the keys the manifest names left them billed, and a
// partial manifest holds a plaintext file list.
func unlistedObjects(listed existingSet, prefix, uploadID string, keys []string) []string {
	return unlistedObjectsIn(listed, uploadRoots(prefix, uploadID), keys)
}

// unlistedObjectsIn is unlistedObjects under roots: an upload's own roots,
// and, for one held rooted, /p/uploads/<id>/ (rootedDelete.sweepRoots,
// #2141), where a release before v0.44.0 left its partial manifest and the
// chunks of a run it didn't finish.
func unlistedObjectsIn(listed existingSet, roots, keys []string) []string {
	known := make(map[string]bool, len(keys))
	for _, k := range keys {
		known[k] = true
	}
	var out []string
	for k := range listed {
		if known[k] {
			continue
		}
		for _, root := range roots {
			if strings.HasPrefix(k, root) {
				out = append(out, k)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// splitNamedByOthers splits keys into those no upload but uploadID names among
// its own objects, which delete removes, and those another upload names, which
// delete never removes (#1021, #1432); namedBy is the uploads that name them.
//
// #2572 review, N2: namedBy is found as kept is (keysNotNamedBy), so it
// names an upload that names a key by the copy of its file a resume kept
// under the prefix cleaned (#2126), which manifest.ReferencingUploads
// doesn't count: the plan said "that other uploads name ()".
func splitNamedByOthers(keys []string, all []*manifest.Manifest, readPrefix, uploadID string) (free, kept, namedBy []string) {
	if len(keys) == 0 {
		return nil, nil, nil
	}
	var others []*manifest.Manifest
	for _, m := range all {
		if m != nil && m.UploadID != uploadID {
			others = append(others, m)
		}
	}
	free = keysNotNamedBy(keys, others, nil, readPrefix)
	isFree := make(map[string]bool, len(free))
	for _, k := range free {
		isFree[k] = true
	}
	for _, k := range keys {
		if !isFree[k] {
			kept = append(kept, k)
		}
	}
	if len(kept) == 0 {
		return free, nil, nil
	}
	for _, m := range others {
		if len(keysNotNamedBy(kept, []*manifest.Manifest{m}, nil, readPrefix)) < len(kept) && !slices.Contains(namedBy, m.UploadID) {
			namedBy = append(namedBy, m.UploadID)
		}
	}
	return free, kept, namedBy
}

// uploadRootOf returns the key prefix of the upload under prefix that key is
// in, "<uploads prefix><id>/", current or legacy (manifest.UploadsPrefixes).
func uploadRootOf(prefix, key string) (string, bool) {
	for _, lp := range manifest.UploadsPrefixes(prefix) {
		if id, _, ok := manifest.UploadIDFromKey(lp, key); ok {
			return lp + id + "/", true
		}
	}
	return "", false
}

// cleanedFilesRootOf returns the files/ root under prefix as path.Join
// cleaned it (manifest.CleanedFilesRoot) that key is in, and whether it is
// in one: x/j/uploads/<id>/files/ for x/j/uploads/<id>/files/a.txt under
// x//j.
func cleanedFilesRootOf(prefix, key string) (string, bool) {
	c := manifest.CleanedPrefix(prefix)
	if c == "" {
		return "", false
	}
	id, name, ok := manifest.UploadIDFromKey(manifest.UploadsPrefix(c), key)
	if !ok || !strings.HasPrefix(name, "files/") {
		return "", false
	}
	root := manifest.CleanedFilesRoot(prefix, id)
	return root, root != ""
}

// cleanedCopies is what listableCopies finds of the copies of an upload's
// files that a resume may have kept under the prefix as path.Join cleaned it
// (#2126). Each map takes a copy's key to whether it is nested
// (uploadCleanedCopies).
type cleanedCopies struct {
	// listable is those in a root that holds an object: the copies a delete
	// or prune looks for.
	listable map[string]bool
	// denied is those in a root S3 denied listing, which it leaves, and
	// deniedRoots maps each such root to why.
	denied      map[string]bool
	deniedRoots map[string]string
}

// unnested returns the keys of copies that aren't nested, sorted: those a
// delete or prune takes when it may list them (uploadCleanedCopies).
func unnested(copies map[string]bool) []string {
	var keys []string
	for k, nested := range copies {
		if !nested {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// listableCopies returns what it finds of copies, keys of the copies of an
// upload's files a resume may have kept under prefix as path.Join cleaned it
// (#2126): those in a files/ root there (cleanedFilesRootOf) that holds an
// object may be stored, asked once each with a one-key LIST. A delete or
// prune of an upload stored since v0.52.0 never listed there, and a role
// whose s3:ListBucket has an s3:prefix condition on the prefix as typed may
// not. So the copies in a root S3 denies listing are returned apart, with
// the root and why, for the caller to leave them and say so, rather than
// refuse what it did before, and for the budget store's record to count
// (withCleanedCopies). Any other error is returned.
func listableCopies(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string,
	copies map[string]bool) (cleanedCopies, error) {
	found := cleanedCopies{listable: map[string]bool{}}
	stored, deniedRoot := map[string]bool{}, map[string]bool{}
	for _, c := range slices.Sorted(maps.Keys(copies)) {
		root, ok := cleanedFilesRootOf(prefix, c)
		if !ok {
			continue
		}
		holds, asked := stored[root]
		if !asked {
			out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
				MaxKeys: aws.Int32(1)})
			switch {
			case isAccessDenied(err):
				deniedRoot[root] = true
				if found.deniedRoots == nil {
					found.deniedRoots = map[string]string{}
				}
				found.deniedRoots[root] = err.Error()
			case err != nil:
				return cleanedCopies{}, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			default:
				holds = len(out.Contents) > 0
			}
			stored[root] = holds
		}
		switch {
		case holds:
			found.listable[c] = copies[c]
		case deniedRoot[root]:
			if found.denied == nil {
				found.denied = map[string]bool{}
			}
			found.denied[c] = copies[c]
		}
	}
	return found, nil
}

// withCleanedCopies is cleaned, the files of ms, the manifests of uploads
// read from prefix, that a deletion counts under prefix as path.Join cleaned
// it (cleanedFilesOf, #2131), with the copies of their files a resume kept
// there, among found's (listableCopies), counted with them (#2126). The
// resume booked them (#2125), and a delete or prune takes them now, but for
// a nested one and, prune, the copy of a file a kept version reads, which it
// keeps. Counted without them, a deletion that kept one found nothing of the
// upload left, and closed its entry whole, which errs low. They are counted
// as cleanedFilesOf counts the files: none of an upload with a key it can't
// count (cleanedFileKeys), and none in a root a listing finds a manifest in
// (uploadOwners.withCleaned), where the deletion keeps them (#2088 review
// H1) and a resume before #2821 booked none; one since books them, and a
// prune's record still takes them for that upload's (#2832). #2165, also
// noted: the record dropped a nested one in an upload root below the
// upload's own that holds a manifest, which the deletion keeps too, as that
// upload's, which the resume didn't book either. #2821: the resume books it
// now, as no name tells whose it is (keptHeld), so it is counted, and the
// entry stays open on it, which errs high where it is that upload's. A copy
// in a root that holds nothing isn't
// among found's, so the deletion doesn't list a root it didn't before for
// an upload with no copy.
//
// #2147 review, M1: a copy in a root S3 denied listing is counted too, and
// left: the record lists its upload's root there, and leaves the upload out
// when S3 denies that (deletionRecord.listCleaned), saying the budget store
// doesn't record the deletion, as for a root of its files it can't list.
// Left out of the count, the deletion found nothing of the upload left, and
// closed its entry whole while the copies stay stored and billed. So a role
// denied there leaves out every direct upload under such a prefix, those
// stored since v0.52.0 too, which have no copy: their entries accrue until a
// `cargoship budget reconcile --apply` that S3 lets list their roots there
// (holdCleanedRoots, #2136), which errs high.
func withCleanedCopies(cleaned map[uploadAt]cleanedFiles, prefix string, found cleanedCopies,
	ms ...*manifest.Manifest) map[uploadAt]cleanedFiles {
	at := manifest.CleanedPrefix(prefix)
	copies := maps.Clone(found.listable)
	if copies == nil {
		copies = map[string]bool{}
	}
	maps.Copy(copies, found.denied)
	if at == "" || len(copies) == 0 {
		return cleaned
	}
	out := maps.Clone(cleaned)
	if out == nil {
		out = map[uploadAt]cleanedFiles{}
	}
	for _, m := range ms {
		if m == nil || !manifest.IsUploadIDSegment(m.UploadID) {
			continue
		}
		root := manifest.UploadKey(at, m.UploadID, "")
		if _, bad := cleanedFileKeys(m, prefix, m.UploadID, root); bad != "" {
			continue
		}
		u := uploadAt{prefix: manifest.NormalizePrefix(prefix), id: m.UploadID}
		c, ok := out[u]
		if !ok {
			c = cleanedFiles{root: root, at: uploadAt{prefix: manifest.NormalizePrefix(at), id: m.UploadID},
				swept: manifest.CleanedFilesRoot(prefix, m.UploadID)} // #2163
		}
		files := maps.Clone(c.files)
		if files == nil {
			files = map[string]bool{}
		}
		for k := range uploadCleanedCopies(m, prefix) {
			if _, counted := copies[k]; counted {
				files[k] = true
			}
		}
		if len(files) > 0 {
			c.files = files
			out[u] = c
		}
	}
	return out
}

// maxNamedCopies is how many copies warnUnlistedCopies names in a root.
const maxNamedCopies = 10

// warnUnlistedCopies says on w that the copies of whose files in roots, the
// roots under prefix listableCopies found S3 denies listing, each with why,
// are left, billed (#2126). #2147 review, R1: it names named, those of them
// the deletion would have deleted (what, "delete" or "prune"). Once it
// removes the manifests (manifests, of whose) that record their files,
// nothing names them. So it says what to do before the deletion goes on, and
// how to remove them after: the warning is said before the prompt, and --yes
// or --force doesn't stop there. `cargoship budget reconcile --apply` closed
// the entries as gone while they stayed billed. #2136: it keeps them open
// while the upload's root there holds objects, or S3 denies listing it
// (holdCleanedRoots), and the warning says so.
func warnUnlistedCopies(w io.Writer, bucket, prefix string, roots map[string]string, named []string, whose, what, manifests string) {
	byRoot := map[string][]string{}
	for _, k := range named {
		if root, ok := cleanedFilesRootOf(prefix, k); ok {
			byRoot[root] = append(byRoot[root], k)
		}
	}
	for _, root := range slices.Sorted(maps.Keys(roots)) {
		_, _ = fmt.Fprintf(w, "⚠️  S3 denied listing s3://%s/%s (%s), where a direct upload before v0.52.0 stored %s files under "+
			"the prefix with its // or . or .. collapsed, so any copies of them a resume kept there are left, billed.",
			bucket, root, roots[root], whose)
		keys := byRoot[root]
		if len(keys) == 0 {
			_, _ = fmt.Fprintf(w, " Allow s3:ListBucket on that prefix to delete them with %s files\n", whose)
			continue
		}
		slices.Sort(keys)
		_, _ = fmt.Fprintf(w, " Once this %s removes %s %s, nothing names them. It would delete these, where stored:\n",
			what, whose, manifests)
		for i, k := range keys {
			if i == maxNamedCopies {
				_, _ = fmt.Fprintf(w, "     ... and %d more, each at its file's path under s3://%s/%s\n", len(keys)-i, bucket, root)
				break
			}
			_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, termsafe.LineFor(w, k))
		}
		_, _ = fmt.Fprintf(w, "   To delete them with %s files, answer no, allow s3:ListBucket on that prefix, and run the %s again. "+
			"If it goes on, check that `aws s3 ls s3://%s/%s` lists no manifest… object, which would make them another "+
			"upload's, then remove each that is stored with `aws s3api delete-object --bucket %s --key <key>`, and on a "+
			"versioned bucket each of its versions (see Resuming, \"Copies at the bucket root from before v0.52.0\"). "+
			"`cargoship budget reconcile --apply` keeps %s budget entries open while s3://%s/%s holds objects, or S3 denies "+
			"listing it\n", whose, what, bucket, strings.TrimSuffix(root, "files/"), bucket, whose, bucket,
			strings.TrimSuffix(root, "files/"))
	}
}

// chunkRootOf returns "<root>/" for a chunk key "<root>/shard-<n>/chunk-<name>",
// the key prefix an upload's chunks share, and whether key has that shape and
// a root. A chunk's prior key (#1637) is in another upload's root, or in a
// bucket named "uploads" in "<prefix>/<id>/", which is in none.
func chunkRootOf(key string) (string, bool) {
	dir, name := path.Split(key)
	if !strings.HasPrefix(name, "chunk-") {
		return "", false
	}
	root, shard := path.Split(strings.TrimSuffix(dir, "/"))
	n, ok := strings.CutPrefix(shard, "shard-")
	if !ok || n == "" || strings.Trim(n, "0123456789") != "" || strings.Trim(root, "/") == "" {
		return "", false
	}
	return root, true
}

// deleteGuard is what the checks before a delete found among the uploads under
// the prefix.
type deleteGuard struct {
	deps       []string             // newer versions whose chain passes through the target (#592)
	refs       []string             // other uploads whose own entries name an object the delete removes (#1022)
	unreadable []unreadableManifest // manifests that exist but couldn't be read, so either could be true (#919)
	all        []*manifest.Manifest // every manifest it read, so delete can keep what another one names (#1432)
	finals     []*manifest.Manifest // the final manifests among all: the versions, which an interrupted upload isn't (#1891)
	// sources are where finals were read from, by upload ID, for the
	// backups beside them (#2802, backupChains). A version read from a
	// rooted location has none, and its backups are read at its UploadKey.
	sources map[string]manifest.ManifestSource

	// interrupted are the uploads among deps and refs that have only a
	// partial manifest: interrupted runs, which resume would finish on the
	// objects the delete removes (#1625).
	interrupted []string

	// pin is the backup of a compaction that may still be undone that
	// builds on the target, whose undo chains the compacted version to it
	// again, or nil (#2826, deleteBackupPin); pinUnread is why the backups
	// couldn't be read, which doesn't stop the delete (warnBackupsUnread).
	// bucket is where the backup is.
	pin       *backupPin
	pinUnread []backupUnread
	bucket    string
}

// guardOverrides are the explicit flags that let a delete go ahead despite a
// guard (#1026). Skipping the confirmation prompt is not one of them.
type guardOverrides struct {
	dependents bool // --allow-dependents
	unreadable bool // --allow-unreadable
}

// checkDeleteGuard lists every manifest under prefix and checks whether
// deleting keys, the objects of upload uploadID, would strand another upload.
// Delete runs it before the confirmation prompt and again just before deleting
// (#1025). The listing is decryption-aware, so encrypted-manifest chains are
// covered. A listing that fails is an error: whether anything depends on the
// upload is then unknown, and no flag overrides that (#1026).
//
// Incremental sync uploads only changed files into a new uploads/<id>/ prefix;
// a later version's effective view still references this upload's objects by
// S3Key, and its chain resolution walks this upload's manifest (#592). A
// version that prune compacted has no parent, but names its former ancestors'
// objects by key (#1022).
//
// #1426: uploadID is the upload being deleted, the ID it is stored as, not the
// one its manifest records. Excluding the recorded ID hid the original of a
// copy, which names the very objects the copy's delete removed. The upload
// itself is not counted unreadable: a copy's manifest, which records another
// upload ID, is refused by the listing, but delete already read it.
//
// #2141: and every manifest under /p/uploads/, where a release before v0.44.0
// stored an upload to s3://b//p, when target, the upload's final manifest,
// or a version the listing under p found records "/p", or when target, or a
// version under p that depends on it, may have been written by such a release
// (rootedListingTrigger). Such a release built a
// version there on one under it or under p/uploads/, so a guard that listed
// only p/uploads/ didn't see it, and the delete stranded it (the #2139
// review, M1). A listing there that fails is an error, as one under p is.
func checkDeleteGuard(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string,
	target *manifest.Manifest, keys []string) (*deleteGuard, error) {
	ids, interruptedIDs, err := listUploadIDs(ctx, s3Client, bucket, prefix)
	if err != nil {
		return nil, fmt.Errorf("unable to verify that no other upload depends on %s, so nothing was deleted; "+
			"fix the listing (permissions, throttling) and retry: %w", uploadID, err)
	}
	all, unreadable, sources := readFinalManifestSources(ctx, s3Client, kmsClient, bucket, prefix, ids)
	// #1625: an interrupted upload's partial manifest records its parent and
	// names its objects as a final one does, and resume finishes the upload
	// on them, so it is a dependent too.
	partials, unreadablePartials := readPartialManifests(ctx, s3Client, kmsClient, bucket, prefix, interruptedIDs)
	if why := rootedListingTrigger(prefix, uploadID, target, keys, append(slices.Clip(all), partials...)); why != "" {
		rootedAll, rootedPartials, rootedUnreadable, err := readRootedManifests(ctx, s3Client, kmsClient, bucket, prefix,
			uploadID, why, slices.Concat(ids, interruptedIDs))
		if err != nil {
			return nil, err
		}
		all, partials = append(all, rootedAll...), append(partials, rootedPartials...)
		unreadable = append(unreadable, rootedUnreadable...)
	}
	unreadable = dropDataFilesAtManifestKeys(bucket, prefix, all, append(unreadable, unreadablePartials...))
	finals := slices.Clip(all)
	all = append(all, partials...)
	var others []unreadableManifest
	for _, u := range unreadable {
		if u.UploadID != uploadID {
			others = append(others, u)
		}
	}
	g := &deleteGuard{
		deps:       manifest.DependentUploads(uploadID, all),
		refs:       manifest.ReferencingUploads(keys, all, prefix, uploadID),
		unreadable: others,
		all:        all,
		finals:     finals,
		sources:    sources,
		bucket:     bucket,
	}
	for _, m := range partials {
		if m.UploadID != uploadID && slices.Contains(g.dependents(), m.UploadID) {
			g.interrupted = append(g.interrupted, m.UploadID)
		}
	}
	// #2826: and the backups beside its dataset's versions, read after the
	// manifests they are beside, as dataset prune reads them. A read S3
	// fails is the delete's error (the #2839 review, finding 1).
	if g.pin, g.pinUnread, err = deleteBackupPin(ctx, s3Client, bucket, prefix, uploadID, target, g); err != nil {
		return nil, fmt.Errorf("unable to read the backups a prune leaves beside the versions of upload %s's dataset, "+
			"which say whether the compaction of one may still be undone onto it, so nothing was deleted; retry once S3 "+
			"answers: %w", uploadID, err)
	}
	return g, nil
}

// dependents is every upload the delete would strand: the chain dependents,
// then the other uploads that name the target's objects.
func (g *deleteGuard) dependents() []string { return unionIDs(g.deps, g.refs) }

// report prints what the guard found about deleting uploadID.
//
// #3054: each ID, read from a manifest or a listing, is written on the line
// that names it, as termsafe.LineFor writes it to stdout.
func (g *deleteGuard) report(uploadID string, o guardOverrides) {
	w := termsafe.Stdout()
	id := termsafe.LineFor(w, uploadID)
	if len(g.unreadable) > 0 {
		// #919: an unreadable manifest could belong to a version that chains
		// through this upload; deleting would strand it.
		termsafe.Printf("\n⛔ %d upload manifest(s) here exist but could not be read, so whether they depend on %s is unknown:\n   %s\n",
			len(g.unreadable), id, unreadableSummaryFor(w, g.unreadable))
		if o.unreadable {
			termsafe.Println("   --allow-unreadable set: proceeding anyway — any of them that depends on this upload WILL be corrupted.")
		}
	}
	if len(g.deps) > 0 {
		termsafe.Printf("\n⛔ %d newer upload(s) chain through %s and reference its objects:\n   %s\n",
			len(g.deps), id, linesFor(w, g.deps))
	}
	if len(g.refs) > 0 {
		termsafe.Printf("\n⛔ %d other upload(s) name objects %s stored (a compacted version, or one that reuses its data):\n   %s\n",
			len(g.refs), id, linesFor(w, g.refs))
	}
	if len(g.interrupted) > 0 {
		termsafe.Printf("   Interrupted:      %s (a partial manifest only; resume would finish it on objects this delete "+
			"removes, so resume it, or delete it, first)\n", linesFor(w, g.interrupted))
	}
	g.reportPin(uploadID, o) // #2826
	if len(g.dependents()) > 0 {
		termsafe.Println("   Deleting it would make those uploads unrestorable.")
		if o.dependents {
			termsafe.Println("   --allow-dependents set: proceeding anyway — the dependent uploads above WILL be corrupted.")
			// #2016 review (#2012): such a writer checks the chain its
			// entry records, and one written before v0.52.0 records none.
			// Round 3: its cycles don't build on a `cargoship sync --force`,
			// which the line named, so removing the entry is the way.
			termsafe.Println("   A ghostship writer that can't read its manifests, and builds on a manifest cache entry written " +
				"before v0.52.0, which records no chain, doesn't see this delete unless its dataset reads files from " +
				"this upload, and its next versions chain through it and don't restore. On each write-only writer " +
				"whose manifest cache entry predates v0.52.0, remove that entry; its heartbeat note names the command. " +
				"Its next cycle uploads a full version as a new dataset. Otherwise it doesn't see this delete until its " +
				"entry expires, on the date the note gives.")
		}
	}
}

// refusal returns the error that stops deleting uploadID, or nil when nothing
// blocks it or each guard that does is explicitly overridden. #3054: each
// ID in it is as termsafe.LineFor writes it to stderr, which shows it.
func (g *deleteGuard) refusal(uploadID string, o guardOverrides) error {
	w := termsafe.Stderr()
	if deps := g.dependents(); len(deps) > 0 && !o.dependents {
		interrupted := ""
		if len(g.interrupted) > 0 {
			interrupted = fmt.Sprintf(" (interrupted, with a partial manifest only: %s)", linesFor(w, g.interrupted))
		}
		pinned := ""
		if g.pin != nil { // #2826
			pinned = "; and " + backupPinned(g.bucket, uploadID, *g.pin)
		}
		return fmt.Errorf("refusing to delete %s: %d dependent upload(s) (%s) would be stranded%s%s; "+
			"re-run with --allow-dependents to delete it anyway", termsafe.LineFor(w, uploadID), len(deps), linesFor(w, deps),
			interrupted, pinned)
	}
	if g.pin != nil && !o.dependents {
		// #2826: dataset prune keeps such a version (#1858).
		return fmt.Errorf("refusing to delete %s, so nothing was deleted: %s. dataset prune keeps such a version. %s "+
			"Re-run with --allow-dependents to delete it anyway", uploadID, backupPinned(g.bucket, uploadID, *g.pin),
			terminalSafe(interruptedCompactionAdvice(g.bucket, *g.pin)))
	}
	if len(g.unreadable) > 0 && !o.unreadable {
		return fmt.Errorf("refusing to delete %s: %d upload manifest(s) under this prefix could not be read, so a version that "+
			"depends on it can't be ruled out (%s); fix access and retry, or re-run with --allow-unreadable to delete it anyway",
			termsafe.LineFor(w, uploadID), len(g.unreadable), unreadableSummaryFor(w, g.unreadable))
	}
	return nil
}

// unionIDs returns the IDs in a, then those in b not already listed.
func unionIDs(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var out []string
	for _, id := range append(append([]string{}, a...), b...) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// keysNotNamedBy returns keys minus every object a manifest in all (read from
// readPrefix) names in its own entries, skipping the manifests in except
// (#1022). Prune uses it so an object another manifest here still reads (a
// version an earlier aborted prune compacted, or a dataset that one split) is
// never deleted with the versions being pruned. An object is named at every
// key a read may find it at (manifest.ObjectKeys, #1637).
//
// #2126: and a direct file's copy that a resume kept under the prefix as
// path.Join cleaned it (manifest.CleanedCopyKey) is named with the file. A
// store can hold the two keys as one object, so deleting the copy of a file
// another manifest reads could delete that file.
func keysNotNamedBy(keys []string, all, except []*manifest.Manifest, readPrefix string) []string {
	skip := make(map[string]bool, len(except))
	for _, m := range except {
		skip[m.UploadID] = true
	}
	named := map[string]bool{}
	for _, m := range all {
		if skip[m.UploadID] {
			continue
		}
		namedKeysOf(m, readPrefix, func(k string) { named[k] = true })
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if !named[k] {
			out = append(out, k)
		}
	}
	return out
}

// namedKeysOf calls name with every key at which m, read from readPrefix,
// names an object among its own entries, as keysNotNamedBy finds them: each
// object's key, every other key a read may find it at (manifest.ObjectKeys,
// #1637), and the copy of a direct file a resume kept under the prefix as
// path.Join cleaned it (manifest.CleanedCopyKey, #2126).
func namedKeysOf(m *manifest.Manifest, readPrefix string, name func(string)) {
	namedObjectsOf(m, readPrefix, func(keys []string) {
		for _, k := range keys {
			name(k)
		}
	})
}

// namedObjectsOf calls name once for each object among m's own entries, read
// from readPrefix, with every key namedKeysOf names it at. #3139's check
// after the deletes counts by it the objects a version reads that a delete or
// a prune removed.
func namedObjectsOf(m *manifest.Manifest, readPrefix string, name func(keys []string)) {
	at := manifest.NewObjectKeys(m, readPrefix)
	for _, k := range manifest.OwnObjectKeys(m, readPrefix) {
		keys := append([]string{k}, at.Alternates(k)...)
		if c, _, ok := manifest.CleanedCopyKey(readPrefix, k); ok {
			keys = append(keys, c)
		}
		name(keys)
	}
}

// deleteS3Objects removes keys from bucket in batches of 1000 (the S3
// DeleteObjects limit), returning the count successfully deleted. Per-key S3
// errors are collected into the returned error but do not stop later batches.
func deleteS3Objects(ctx context.Context, s3Client *s3.Client, bucket string, keys []string) (int, error) {
	deleted, _, err := deleteS3ObjectsConfirmed(ctx, s3Client, bucket, keys)
	return deleted, err
}

// deleteS3ObjectsConfirmed is deleteS3Objects, with the keys S3 confirmed
// deleted (deleteKeyBatches), for the budget store's record of the deletion
// (#1473). Prune deletes through a sentDeletes, for #3139's check after.
func deleteS3ObjectsConfirmed(ctx context.Context, s3Client s3DeleteObjectsAPI, bucket string, keys []string) (int, []string, error) {
	confirmed, failed, err := deleteKeyBatches(ctx, s3Client, bucket, keys, 0, nil)
	if err != nil {
		return len(confirmed), confirmed, err
	}
	if n := manifest.UnconfirmedCount(keys, confirmed, failed); n > 0 {
		errs := make([]string, 0, len(failed))
		for _, e := range failed {
			// #3054: a key, read from a manifest, as stderr shows it.
			errs = append(errs, fmt.Sprintf("%s: %s", termsafe.LineFor(termsafe.Stderr(), aws.ToString(e.Key)),
				aws.ToString(e.Message)))
		}
		return len(confirmed), confirmed, fmt.Errorf("%d object(s) failed to delete: %s", n, strings.Join(errs, "; "))
	}
	return len(confirmed), confirmed, nil
}

// unreadableManifest is an upload whose manifest exists but couldn't be read.
type unreadableManifest struct {
	UploadID string
	Err      error
	// Prefix is the prefix a partial manifest that records another upload
	// ID records, which says whether delete removes the copy (#2511 review
	// 2, S2): namesOthersRootedRoots.
	Prefix string
}

// unreadableSummaryFor names up to five unreadable uploads with their errors,
// each upload's ID and error as termsafe.LineFor writes them to w, so one
// read from a listing or a manifest stays on the line that names it (#3054,
// #3071).
func unreadableSummaryFor(w io.Writer, u []unreadableManifest) string {
	var parts []string
	for i, m := range u {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(u)-5))
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", termsafe.LineFor(w, m.UploadID), termsafe.LineFor(w, fmt.Sprint(m.Err))))
	}
	return strings.Join(parts, "; ")
}

// interruptedQuietPeriod is how long ago an interrupted upload's partial
// manifest must have been saved before delete removes the upload (#1534). A
// running upload saves it every 30 seconds.
const interruptedQuietPeriod = 5 * time.Minute

// uploadManifestState is what an upload's own uploads/<id>/ holds of its
// manifests (#1534), and when anything else there was last written (#1621).
type uploadManifestState struct {
	final   bool      // a final manifest is stored
	partial []string  // the keys of its partial manifests
	saved   time.Time // the newest partial manifest's LastModified
	written time.Time // the newest LastModified of any other object there
	now     time.Time // S3's clock at the listing (its Date header), else the local one

	// unreadable is why its partial manifest can't be read, when
	// --allow-unreadable deletes it anyway (#1714); nil otherwise.
	unreadable error

	// dated are the roots outside its own uploads/<id>/, each as
	// s3://bucket/root, whose objects' dates written holds too (date, the
	// #2572 review, I1), and writtenAt is the one the newest of them is
	// under, "" when it is under its own.
	dated     []string
	writtenAt string
}

// date adds to st newest, the date of the newest object under root, in
// bucket (newestUnder): one of the roots outside the upload's own
// uploads/<id>/ that a delete of it takes objects from (the #2572 review,
// I1). A direct run of a release before v0.52.0 to a prefix with a // or a .
// or .. segment stores its files under the prefix as path.Join cleaned it
// (#2052), and one to s3://b//p under /p/uploads/<id>/ (#2141), so one whose
// partial-manifest saves keep failing (#1160) shows only there, and a delete
// that dated only its own roots took the files of a run still storing them.
func (st *uploadManifestState) date(bucket, root string, newest time.Time) {
	url := "s3://" + bucket + "/" + root
	st.dated = append(st.dated, url)
	if newest.After(st.written) {
		st.written, st.writtenAt = newest, url
	}
}

// newestUnder returns the newest LastModified of the objects under root, in
// bucket, zero when it holds none.
func newestUnder(ctx context.Context, client s3ListObjectsAPI, bucket, root string) (time.Time, error) {
	var newest time.Time
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return newest, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
		}
		for _, o := range page.Contents {
			if lm := aws.ToTime(o.LastModified); lm.After(newest) {
				newest = lm
			}
		}
	}
	return newest, nil
}

// listUploadManifestState lists everything under upload uploadID's own
// uploads/<id>/, current and pre-#1012 forms: its manifests, and when
// anything else there was last written. A running upload whose partial
// manifest saves keep failing (#1160) shows only by the chunks it stores, so
// the manifests alone can't tell it from an interrupted one (#1621).
func listUploadManifestState(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, uploadID string) (uploadManifestState, error) {
	var st uploadManifestState
	for _, root := range uploadRoots(prefix, uploadID) {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return st, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			if t, ok := awsmiddleware.GetServerTime(page.ResultMetadata); ok && st.now.IsZero() {
				st.now = t
			}
			for _, o := range page.Contents {
				key, lm := aws.ToString(o.Key), aws.ToTime(o.LastModified)
				switch name := strings.TrimPrefix(key, root); {
				case isFinalManifestName(name):
					st.final = true
				case isPartialManifestName(name):
					st.partial = append(st.partial, key)
					if lm.After(st.saved) {
						st.saved = lm
					}
				case lm.After(st.written):
					st.written = lm
				}
			}
		}
	}
	if st.now.IsZero() {
		st.now = time.Now()
	}
	return st, nil
}

// refusal returns why the interrupted upload uploadID can't be deleted now,
// or nil (also for a nil st, an upload with a final manifest). One that
// completed since delete first looked is a complete upload now; one whose
// partial manifest, or anything else under it, was written within
// interruptedQuietPeriod may still be running, and the final manifest it then
// writes would name chunks that are gone. S3's clock is used, so a local
// clock that runs fast can't make a running upload look stopped.
func (st *uploadManifestState) refusal(uploadID string) error {
	if st == nil {
		return nil
	}
	if st.final {
		return fmt.Errorf("refusing to delete %s: its final manifest is stored now, so it was resumed and completed "+
			"while delete ran; run delete again to delete the completed upload", uploadID)
	}
	if age := st.now.Sub(st.saved); age < interruptedQuietPeriod {
		return fmt.Errorf("refusing to delete %s: it has no final manifest, and its partial manifest was saved %s ago, so the "+
			"upload may still be running (a running upload saves it every 30 seconds). Deleting it would leave the final "+
			"manifest it writes naming chunks that are gone. Make sure it has stopped, and retry once the partial manifest "+
			"is %s old", uploadID, max(age, 0).Round(time.Second), interruptedQuietPeriod)
	}
	// #1621: a running upload whose partial manifest saves keep failing
	// (#1160) has an old one, but still stores chunks. The #2572 review, I1:
	// or files, under a root outside its own (date).
	if age := st.now.Sub(st.written); age < interruptedQuietPeriod {
		under, what := "under it", "chunks"
		if st.writtenAt != "" {
			under, what = "under "+st.writtenAt+", where a run of a release before v0.52.0 stores its objects,", "objects"
		}
		roots := "uploads/" + uploadID + "/"
		for _, r := range st.dated {
			roots += " or " + r
		}
		return fmt.Errorf("refusing to delete %s: it has no final manifest, and an object %s was written %s ago, so the "+
			"upload may still be running (one whose partial manifest can't be saved shows only by the %s it stores). "+
			"Deleting it would leave the final manifest it writes naming %s that are gone. Make sure it has stopped, and "+
			"retry once nothing under %s has been written for %s", uploadID, under, max(age, 0).Round(time.Second), what, what,
			roots, interruptedQuietPeriod)
	}
	return nil
}

// loadInterruptedUpload reads the partial manifest of upload uploadID, whose
// final manifest isn't stored: notFound is that download's error, returned
// as it is when there is no partial manifest either (#1534).
//
// A partial manifest that can't be read, corrupt or under a KMS key the
// caller can't use, is refused unless allowUnreadable (#1714). With it, the
// upload is read as one that names nothing, so every object under its own
// uploads/<id>/ is deleted as one its manifest doesn't name (#1432), the
// partial manifest last. Nothing it stored is missed: delete takes only the
// objects under those roots from a partial manifest anyway (#1534).
func loadInterruptedUpload(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string,
	allowRelocated, allowUnreadable bool, notFound error) (uploadManifestState, *manifest.Manifest, error) {
	st, err := listUploadManifestState(ctx, s3Client, bucket, prefix, uploadID)
	if err != nil {
		return st, nil, fmt.Errorf("upload %s has no final manifest, and its partial manifest can't be looked for: %w", uploadID, err)
	}
	if len(st.partial) == 0 {
		return st, nil, notFound
	}
	m, err := manifest.DownloadPartialManifestFromS3WithDecryption(ctx, s3Client, kmsClient, bucket, prefix, uploadID)
	switch {
	case err == nil:
	case manifest.IsNotFound(err):
		return st, nil, fmt.Errorf("upload %s has no final manifest, and its partial manifest can't be read: %w", uploadID, err)
	case !allowUnreadable:
		return st, nil, fmt.Errorf("upload %s has no final manifest, and its partial manifest can't be read: %w. Fix the access "+
			"and retry, or, if the upload is abandoned, re-run with --allow-unreadable to delete every object under its "+
			"uploads/%s/", uploadID, err, uploadID)
	default:
		st.unreadable = err
		return st, &manifest.Manifest{UploadID: uploadID, Bucket: bucket, Prefix: prefix}, nil
	}
	// #2514 (#2511 review, I1): --allow-relocated re-keys a final manifest
	// to the upload it is read as (RelocateUploadID), not a partial one,
	// which keeps the ID of the run that wrote it. A copy of one that records
	// "/p" named the original's rooted roots, /p/uploads/<original>/, so the
	// delete of the copy listed the original's objects there for deletion,
	// and aborted its multipart uploads there. Such a copy is refused, with
	// --allow-relocated or without: without, the refusal below named that
	// flag as the way (#2511 review 2).
	//
	// #2577: "a release before v0.52.0", not v0.44.0. A v0.44.0-v0.44.1
	// `create upload --prefix /p` saved a partial manifest that records "/p"
	// under p/uploads/<id>/, and stored its chunks, and their multipart
	// uploads, under /p/uploads/<id>/, and so did a resume of one until
	// v0.51.1.
	if namesOthersRootedRoots(m.UploadID, m.Prefix, prefix, uploadID) {
		return st, nil, refusedLoad{rootedCopyRefusal(bucket, prefix, uploadID, m)}
	}
	if m.UploadID != uploadID && !allowRelocated {
		return st, nil, fmt.Errorf("the partial manifest of upload %s records upload ID %q, so it was copied or moved here; "+
			"re-run with --allow-relocated to delete only the objects under uploads/%s/", uploadID, m.UploadID, uploadID)
	}
	return st, m, nil
}

// recordedRootedRoot returns the root a release before v0.44.0 stored the
// objects of upload uploadID in for recorded, the rooted prefix its manifest
// records (manifest.IsRootedPrefix): /p/uploads/<id>/ for "/p", and
// /p//uploads/<id>/ for "/p/" (#2545).
func recordedRootedRoot(recorded, uploadID string) string {
	if roots := manifest.RootedUploadRoots(&manifest.Manifest{UploadID: uploadID, Prefix: recorded}); len(roots) > 0 {
		return roots[0]
	}
	return ""
}

// partialCopiedFrom says, after the ID of upload uploadID in delete's
// summary, that its partial manifest records upload recorded, when it
// does: a copy's, which --allow-relocated doesn't re-key (#2514), and whose
// delete leaves upload recorded's objects (#2521). It is "" otherwise. It
// is written to w, with recorded as termsafe.LineFor writes it (#3054).
func partialCopiedFrom(w io.Writer, recorded, uploadID string) string {
	if recorded == uploadID {
		return ""
	}
	return fmt.Sprintf(" (its partial manifest was copied or moved from upload %s, which is not touched)",
		termsafe.LineFor(w, recorded))
}

// printRelocated says on w that upload uploadID, read under prefix, was
// copied or moved there: m, its manifest, records another prefix, and a
// copy's partial manifest another upload ID too, which is as
// termsafe.LineFor writes it to w (#3054).
func printRelocated(w io.Writer, uploadID, prefix string, m *manifest.Manifest) {
	// #2567 review, I2: the upload read, as the summary names it (#2521); a
	// copy's partial manifest records another's ID.
	records := fmt.Sprintf("manifest records prefix %q", m.Prefix)
	if m.UploadID != uploadID {
		records = fmt.Sprintf("partial manifest records prefix %q and upload %s", m.Prefix, termsafe.LineFor(w, m.UploadID))
	}
	_, _ = fmt.Fprintf(w, "\n⚠️  Upload %s's %s, but it was read from %q: it was copied or moved here.\n"+
		"   Only its objects under %q are deleted; anything still under %q is not touched.\n",
		uploadID, records, prefix, prefix, m.Prefix)
}

// namesOthersRootedRoots says whether the manifest of upload uploadID, read
// under prefix, records another upload ID, recorded, and the prefix "/p" of
// p, prefix, as a copy of an interrupted upload a run of a release before
// v0.52.0 that recorded "/p" left does (#2514, #2577). Its keys name that upload's
// objects and multipart uploads under /p/uploads/<recorded>/, which a delete
// of the copy reaches from p. Read under another prefix, nothing of that
// upload's is reached, as HeldRootedAt and rootedMultipartRoots look only
// under the prefix read, and the copy's own objects are deleted, as v0.53.0
// deleted them (#2511 review 2, N-a).
func namesOthersRootedRoots(recorded, recordedPrefix, prefix, uploadID string) bool {
	return recorded != uploadID && manifest.IsRootedPrefix(recordedPrefix) &&
		manifest.NormalizePrefix(recordedPrefix) == manifest.NormalizePrefix(prefix)
}

// rootedCopyRemedy says how upload uploadID under prefix, a copy of upload
// recorded that delete refuses (namesOthersRootedRoots), is removed: by hand
// (#2514). Prune's refusal names it too (#2511 review 2, S2). #2511 review 3,
// W1: first, as until it is gone prune is refused there, and so is the
// delete of the original, whose guard can't read the copy's partial manifest
// (readPartialManifests); then the original is deleted. It is for an error,
// with the root and recorded as termsafe.LineFor writes them to stderr
// (#3054).
func rootedCopyRemedy(bucket, prefix, uploadID, recorded string) string {
	w := termsafe.Stderr()
	recorded = termsafe.LineFor(w, recorded)
	return fmt.Sprintf("Remove the copy first, by hand: delete the objects under s3://%s/%s. Until they are gone, "+
		"prune under this prefix is refused, and so is the delete of upload %s there, as the copy's partial manifest "+
		"is one neither can read. Then, to remove upload %s too, delete it by its own URL", bucket,
		termsafe.LineFor(w, uploadRoots(prefix, uploadID)[0]), recorded, recorded)
}

// rootedCopyRefusal is delete's refusal of upload uploadID, read under
// prefix, whose partial manifest m records another upload ID and the
// prefix "/p" of p (namesOthersRootedRoots, #2514), with the ID m records
// and the root as termsafe.LineFor writes them to stderr (#3054).
func rootedCopyRefusal(bucket, prefix, uploadID string, m *manifest.Manifest) error {
	w := termsafe.Stderr()
	return fmt.Errorf("refusing to delete upload %s: its partial manifest records upload ID %q "+
		"and the prefix %q, so it is a copy of upload %s, and its keys name that upload's objects and multipart "+
		"uploads, which may be under s3://%s/%s, where a release before v0.52.0 stored them. Nothing was deleted: "+
		"--allow-relocated deletes only a copy's own objects, and a partial manifest isn't re-keyed to the copy, as "+
		"a final one is. %s",
		uploadID, m.UploadID, m.Prefix, termsafe.LineFor(w, m.UploadID), bucket,
		termsafe.LineFor(w, recordedRootedRoot(m.Prefix, m.UploadID)), rootedCopyRemedy(bucket, prefix, uploadID, m.UploadID))
}

// refusedLoad is a refusal of the delete found while its manifest was looked
// for (#2511 review): returned as it is, not as a failure to read one.
type refusedLoad struct{ err error }

func (r refusedLoad) Error() string { return r.err.Error() }
func (r refusedLoad) Unwrap() error { return r.err }

// recheckedRootedOpen refuses the delete of upload uploadID, which has no
// manifest, when the re-check of the multipart uploads under its rooted root
// just before the delete, now, doesn't find what the first look, before,
// found (#2484, #2511 review, N2): a failed listing that the summary and the
// prompt didn't show, or one the summary said failed that lists now, whose
// multipart uploads it would abort unshown, or one S3 refused that fails
// otherwise. Each is the listings that failed (orphanState.rootedOpen).
//
// #2545: root by root, as the upload has two of its own (rootedOwnRoots):
// one listed before whose re-check fails is refused though the other's
// listing failed both times.
func recheckedRootedOpen(uploadID, bucket string, before, now []*rootedListing) error {
	const head = "unable to re-check upload %s just before the delete, so nothing was deleted: "
	at := func(ls []*rootedListing, root string) *rootedListing {
		for _, l := range ls {
			if l.root == root {
				return l
			}
		}
		return nil
	}
	for _, n := range now {
		switch b := at(before, n.root); {
		case b == nil:
			return fmt.Errorf(head+"the listing of the multipart uploads under s3://%s/%s failed (%w), where it listed "+
				"them before the prompt", uploadID, bucket, n.root, n.err)
		case isAccessDenied(b.err) != isAccessDenied(n.err):
			return fmt.Errorf(head+"the listing of the multipart uploads under s3://%s/%s failed otherwise than before "+
				"the prompt (%w; before: %v)", uploadID, bucket, n.root, n.err, b.err)
		}
	}
	for _, b := range before {
		if at(now, b.root) == nil {
			return fmt.Errorf(head+"the listing of the multipart uploads under s3://%s/%s, which failed before the "+
				"prompt (%v), lists them now, and what it lists wasn't shown. Run delete again", uploadID, bucket, b.root,
				b.err)
		}
	}
	return nil
}

// orphanQuietPeriod is how long nothing under an upload with no manifest must
// have been written before delete removes it (#1563). Such a run saves no
// partial manifest to show it is alive, only its objects, and a chunk can take
// minutes to store.
const orphanQuietPeriod = 15 * time.Minute

// orphanState is what an upload's own uploads/<id>/ holds when it has no
// manifest, final or partial (#1563).
type orphanState struct {
	objects  int         // objects under it
	oldest   time.Time   // the oldest object's LastModified
	written  time.Time   // the newest object's LastModified
	manifest bool        // a final or partial manifest is stored now
	open     openUploads // the multipart uploads in progress under it, and under its rooted roots (#2484)
	now      time.Time   // S3's clock at the listing, else the local one
	// rootedOpen is each listing of the multipart uploads under its rooted
	// roots that failed (#2484), for rootedOrphanProbe to judge; those
	// listed are in open. #2545: each root is listed on its own, as the
	// upload has two of its own (rootedOwnRoots): one listed past another
	// that failed is aborted, not left open unnamed.
	rootedOpen []*rootedListing
}

// listOrphanState lists everything under upload uploadID's own uploads/<id>/,
// current and pre-#1012 forms, and the multipart uploads in progress there
// (listOpenUploads).
//
// #2484: and the multipart uploads in progress under its rooted roots
// (rootedOrphanRoots), where a run of a release before v0.52.0 for s3://b//p
// that stopped while storing a chunk left one, billed (#2577). delete listed only
// uploads/<id>/, so it never aborted that one, nor named it, nor found an
// upload that had nothing else stored. A listing there that fails is
// st.rootedOpen, judged with the probe of the objects there
// (rootedOrphanProbe).
func listOrphanState(ctx context.Context, client *s3.Client, bucket, prefix, uploadID string) (orphanState, error) {
	var st orphanState
	// #3147 review round 6: the multipart uploads first, then the objects, so
	// a chunk whose multipart upload completes between the two listings is in
	// one of them: listed the other way round, it was in neither, and a look,
	// or the re-check just before the delete, took a run still storing it for
	// one that had stopped. S3's clock is the first listing's.
	open, err := listOpenUploads(ctx, client, bucket, prefix, uploadID)
	if err != nil {
		return st, err
	}
	roots, _ := orphanMultipartRoots(prefix, uploadID)
	for _, root := range roots {
		rooted, _, err := listOpenUploadsUnder(ctx, client, bucket, []string{root}, manifest.NormalizePrefix(prefix))
		switch {
		case errors.As(err, new(*mpuPartsError)):
			// #2511 review, I2: one is open there, listed: whether a run
			// is still storing that chunk can't be told, and it can't be
			// aborted unseen, so the delete is refused (loadOrphanUpload).
			return st, err
		case err != nil:
			st.rootedOpen = append(st.rootedOpen, &rootedListing{root: root, err: err})
		default:
			open.add(rooted)
		}
	}
	st.open, st.now = open, open.now
	for _, root := range uploadRoots(prefix, uploadID) {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return st, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				st.objects++
				lm := aws.ToTime(o.LastModified)
				if lm.After(st.written) {
					st.written = lm
				}
				if st.oldest.IsZero() || lm.Before(st.oldest) {
					st.oldest = lm
				}
				if name := strings.TrimPrefix(aws.ToString(o.Key), root); isFinalManifestName(name) || isPartialManifestName(name) {
					st.manifest = true
				}
			}
		}
	}
	return st, nil
}

// holdsNothing reports whether st, an upload's with no manifest, holds no
// object and no multipart upload in progress: nothing of it is stored under
// its uploads/<id>/, nor in progress under its rooted roots, as delete finds
// an upload (loadOrphanUpload), and as the check after a delete's or a
// prune's deletes finds what is left of one (removal.leftUnjudged).
func (st *orphanState) holdsNothing() bool {
	return st.objects == 0 && st.open.active.IsZero() && len(st.open.stale) == 0
}

// openUploads is what multipart uploads are in progress under an upload's
// own uploads/<id>/ (#1563, #1616). A multipart upload's object doesn't exist
// until it completes, so its parts are the only sign of a chunk being
// stored, and S3 bills them until it is completed or aborted.
type openUploads struct {
	stale     []types.MultipartUpload // received no part within orphanQuietPeriod: delete aborts them
	active    time.Time               // the newest part (else start) of one still receiving parts
	activeKey string                  // that one's key (#2511 review, N1)
	now       time.Time               // S3's clock at the listing, else the local one
	keys      []string                // the key of each one listed, stale or active (#2877)
}

// s3MultipartAPI is the multipart calls delete makes; *s3.Client satisfies
// it.
type s3MultipartAPI interface {
	s3.ListMultipartUploadsAPIClient
	s3.ListPartsAPIClient
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// listOpenUploads lists the multipart uploads in progress under upload
// uploadID's own uploads/<id>/, current and pre-#1012 forms, with their
// parts. One that received a part within orphanQuietPeriod is a run storing a
// chunk there (active); any other was left by a run that stopped (stale),
// and delete aborts it (#1616). Only a multipart upload whose key is under
// those roots is counted, so a server that ignores the listing's Prefix
// can't have another upload's aborted.
//
// #2141: and under each of extra, the rooted roots of an upload held rooted,
// where a run of a release before v0.44.0 stored its chunks.
func listOpenUploads(ctx context.Context, client s3MultipartAPI, bucket, prefix, uploadID string, extra ...string) (openUploads, error) {
	st, _, err := listOpenUploadsUnder(ctx, client, bucket, uploadRoots(prefix, uploadID), "")
	if err != nil || len(extra) == 0 {
		return st, err
	}
	rooted, _, err := listOpenUploadsUnder(ctx, client, bucket, extra, manifest.NormalizePrefix(prefix))
	st.add(rooted)
	return st, err
}

// listOpenUploadsUnder is listOpenUploads of the multipart uploads under
// roots, rooted roots of the prefix p when p isn't "" (#2484). With an error,
// root is the root whose listing failed, or that holds the multipart upload
// whose parts couldn't be listed, a *mpuPartsError (#2511 review, I2).
func listOpenUploadsUnder(ctx context.Context, client s3MultipartAPI, bucket string, roots []string, p string) (
	openUploads, string, error) {
	var st openUploads
	seen := map[[2]string]bool{}
	var mpus []types.MultipartUpload
	var under []string // the root each of mpus is under
	for _, root := range roots {
		pages := s3list.NewListMultipartUploadsPaginator(client, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket), Prefix: aws.String(root)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return st, root, fmt.Errorf("list the multipart uploads under s3://%s/%s, which show whether a run is "+
					"still storing a chunk there: %w", bucket, root, err)
			}
			if t, ok := awsmiddleware.GetServerTime(page.ResultMetadata); ok && st.now.IsZero() {
				st.now = t
			}
			for _, u := range page.Uploads {
				id := [2]string{aws.ToString(u.Key), aws.ToString(u.UploadId)}
				if !strings.HasPrefix(id[0], root) || seen[id] {
					continue
				}
				seen[id] = true
				mpus = append(mpus, u)
				under = append(under, root)
				st.keys = append(st.keys, id[0])
			}
		}
	}
	if st.now.IsZero() {
		st.now = time.Now()
	}
	for i, u := range mpus {
		last, err := lastPartTime(ctx, client, bucket, u)
		if err != nil {
			return st, under[i], &mpuPartsError{bucket: bucket, key: aws.ToString(u.Key), root: under[i], rooted: p, err: err}
		}
		if st.now.Sub(last) < orphanQuietPeriod {
			if last.After(st.active) {
				st.active, st.activeKey = last, aws.ToString(u.Key)
			}
			continue
		}
		st.stale = append(st.stale, u)
	}
	return st, "", nil
}

// add adds the multipart uploads o lists to those st lists (#2484): those
// under an upload's rooted roots to those under its own uploads/<id>/.
func (st *openUploads) add(o openUploads) {
	st.stale = append(st.stale, o.stale...)
	st.keys = append(st.keys, o.keys...)
	if o.active.After(st.active) {
		st.active, st.activeKey = o.active, o.activeKey
	}
}

// mpuPartsError is a failure to list the parts of a multipart upload a
// listing found open under root, at key (#2511 review, I2). It is open, but
// whether a run is still storing that chunk can't be told, nor can it be
// aborted unjudged, so the delete is refused. On AWS this is what a role
// whose object actions are granted on b/p/* gets for a key under the rooted
// root /p/uploads/<id>/ (rooted is p): s3:ListMultipartUploadParts and
// s3:AbortMultipartUpload are granted per object key, and b/p/* doesn't
// cover b//p/.
type mpuPartsError struct {
	bucket, key, root string
	rooted            string // p, for a rooted root of the prefix p
	err               error
}

func (e *mpuPartsError) Error() string {
	grant := fmt.Sprintf("s3:ListMultipartUploadParts and s3:AbortMultipartUpload on arn:aws:s3:::%s/%s*", e.bucket, e.root)
	if e.rooted != "" {
		grant += fmt.Sprintf(", where %s, which a grant on arn:aws:s3:::%s/%s/* doesn't cover",
			rootedStoredAt(e.bucket, e.rooted, e.root), e.bucket, e.rooted)
	}
	way := "allow " + grant
	if !isAccessDenied(e.err) {
		way = "fix the listing (permissions, throttling): it takes " + grant
	}
	return fmt.Sprintf("a multipart upload is open at s3://%s/%s, and the listing of its parts failed (%v), so whether a "+
		"run is still storing that chunk can't be told, and it isn't aborted unjudged. To delete the upload, %s, and run "+
		"delete again", e.bucket, e.key, e.err, way)
}

func (e *mpuPartsError) Unwrap() error { return e.err }

// rootedMultipartRoots returns the rooted roots delete lists the multipart
// uploads of upload m, read under prefix, under, besides its own
// uploads/<id>/: those of one held rooted (rootedDelete.listed), and, for one
// that records "/p", read under p, that isn't, as one moved to
// p/uploads/<id>/ isn't, its rooted roots too (#2484). A run of a release
// before v0.52.0 that stopped while storing a chunk of it left the multipart
// upload of that chunk open there, and a move of the upload's objects moves
// no multipart upload. A copy read under another prefix (#1023) has none.
//
// #2514 (#2511 review, I1): they are built from uploadID, the upload
// deleted, not from the ID m records, which a copy's partial manifest keeps
// as the original's. #2511 review, N3: for one that isn't held rooted, only
// /p/uploads/<id>/: the other root is in the uploads/ tree of the prefix
// path.Join cleaned, another dataset's, where nothing says a multipart
// upload is this one's. That root is skipped, and the delete says so
// (mpuPlaces.notListed, #2511 review 2, N-d).
func rootedMultipartRoots(rooted *rootedDelete, m *manifest.Manifest, prefix, uploadID string) (listed, skipped []string) {
	if rooted != nil {
		return rooted.listed(), nil
	}
	if manifest.NormalizePrefix(m.Prefix) != manifest.NormalizePrefix(prefix) {
		return nil, nil
	}
	return firstRoot(manifest.RootedUploadRoots(&manifest.Manifest{UploadID: uploadID, Prefix: m.Prefix}))
}

// orphanMultipartRoots returns the rooted roots delete lists the multipart
// uploads of upload uploadID, which has no manifest under prefix, under
// (#2484): /p/uploads/<id>/ and /p//uploads/<id>/ (rootedOwnRoots, #2545)
// only (rootedMultipartRoots, #2511 review, N3), and skipped, the cleaned
// root it doesn't; none at a bucket root.
func orphanMultipartRoots(prefix, uploadID string) (listed, skipped []string) {
	own := rootedOwnRoots(prefix, uploadID)
	for _, r := range rootedOrphanRoots(prefix, uploadID) {
		if slices.Contains(own, r) {
			listed = append(listed, r)
		} else {
			skipped = append(skipped, r)
		}
	}
	return listed, skipped
}

// firstRoot splits roots, rooted roots in manifest.RootedUploadRoots' order,
// into /p/uploads/<id>/ and the rest; each is nil when empty.
func firstRoot(roots []string) (first, rest []string) {
	if len(roots) == 0 {
		return nil, nil
	}
	if len(roots) > 1 {
		rest = roots[1:]
	}
	return roots[:1], rest
}

// refusal returns why upload uploadID can't be deleted while a multipart
// upload under it is receiving parts, or nil (also for a nil o): a run is
// storing a chunk there, and the manifest it writes would name objects that
// are gone (#1563, #1616). S3's clock is used, so a local clock that runs
// fast can't make a running one look stopped.
//
// #2511 review, N1: it names the multipart upload, in bucket, which may be
// under the upload's rooted root (#2484), not under its uploads/<id>/.
func (o *openUploads) refusal(bucket, uploadID string) error {
	if o == nil || o.active.IsZero() {
		return nil
	}
	where := "under uploads/" + uploadID + "/"
	if o.activeKey != "" {
		where = "at s3://" + bucket + "/" + termsafe.LineFor(termsafe.Stderr(), o.activeKey) // #3054
	}
	return fmt.Errorf("refusing to delete %s: a multipart upload %s received a part %s ago, so a sync or "+
		"upload storing a chunk there may still be running, and the manifest it writes would name objects that are gone. "+
		"Make sure it has stopped, and retry once no multipart upload there has received a part for %s",
		uploadID, where, max(o.now.Sub(o.active), 0).Round(time.Second), orphanQuietPeriod)
}

// mpuPlaces is where delete lists the multipart uploads of upload uploadID,
// read under prefix in bucket (#2511 review, N1, I3): its own uploads/<id>/
// (uploadRoots), and the rooted roots it lists (#2484); skipped are those
// it doesn't (rootedMultipartRoots). cleaned is its root under the prefix
// as path.Join cleaned it, for an interrupted upload it takes files from
// there (cleanedOpenUploads, the #2572 review, I1).
type mpuPlaces struct {
	bucket, prefix, uploadID string
	rooted, skipped, cleaned []string
}

// notListed prints on w, in the delete's dry run and beside its result,
// each rooted root of the upload whose multipart uploads delete doesn't list
// (#2511 review 2, N-d): one of the upload's open there isn't aborted, and
// nothing else says so.
func (p mpuPlaces) notListed(w io.Writer) {
	for _, r := range p.skipped {
		_, _ = fmt.Fprintf(w, "⚠️ Not listed:       s3://%s/%s, where a release before v0.44.0 stored a direct upload's "+
			"files for s3://%s//%s: it is in another dataset's uploads/ tree, so the multipart uploads there aren't "+
			"listed, and one open there isn't aborted; S3 bills its parts until it is. To abort one, list them with "+
			"`aws s3api list-multipart-uploads --bucket %s --prefix %s`, check from its key and start time that it is "+
			"this upload's, not that dataset's, and abort it with `aws s3api abort-multipart-upload`\n", p.bucket, r,
			p.bucket, manifest.NormalizePrefix(p.prefix), p.bucket, r)
	}
}

// rootsOf returns, in order, the roots of p that hold one of keys, and
// whether one of those is rooted.
func (p mpuPlaces) rootsOf(keys []string) (roots []string, rooted bool) {
	own := uploadRoots(p.prefix, p.uploadID)
	for _, root := range slices.Concat(own, p.rooted, p.cleaned) {
		for _, k := range keys {
			if strings.HasPrefix(k, root) {
				roots = append(roots, root)
				rooted = rooted || slices.Contains(p.rooted, root)
				break
			}
		}
	}
	return roots, rooted
}

// where names the roots the multipart uploads at keys are under: its own
// uploads/<id>/ as such, a rooted root in full, as that is no root under the
// prefix.
func (p mpuPlaces) where(keys []string) string {
	roots, _ := p.rootsOf(keys)
	own := uploadRoots(p.prefix, p.uploadID)
	names := make([]string, 0, len(roots))
	ownNamed := false
	for _, r := range roots {
		if slices.Contains(own, r) {
			if !ownNamed {
				names = append(names, "uploads/"+p.uploadID+"/")
				ownNamed = true
			}
			continue
		}
		names = append(names, "s3://"+p.bucket+"/"+r)
	}
	if len(names) == 0 {
		return "uploads/" + p.uploadID + "/"
	}
	return strings.Join(names, " and ")
}

// grants names the object-level grants an abort of the multipart uploads
// at keys takes: s3:AbortMultipartUpload is granted per object key, so on
// each root they are under, and a grant on b/p/* doesn't cover a key under
// the rooted root /p/uploads/<id>/.
func (p mpuPlaces) grants(keys []string) string {
	roots, rooted := p.rootsOf(keys)
	if len(roots) == 0 {
		roots = uploadRoots(p.prefix, p.uploadID)[:1]
	}
	arns := make([]string, len(roots))
	for i, r := range roots {
		arns[i] = "arn:aws:s3:::" + p.bucket + "/" + r + "*"
	}
	g := strings.Join(arns, " and ")
	if np := manifest.NormalizePrefix(p.prefix); rooted {
		g += fmt.Sprintf(" (a grant on arn:aws:s3:::%s/%s/* doesn't cover a key under s3://%s//%s/)", p.bucket, np,
			p.bucket, np)
	}
	return g
}

// openKeys returns the keys of the multipart uploads open lists, and kept's:
// each one listed, not only the newest that is receiving parts (activeKey),
// so a nested root that only another one marks is named too (#2877 review).
func openKeys(open *openUploads, kept []types.MultipartUpload) []string {
	return slices.Concat(open.keys, mpuKeys(open.stale), mpuKeys(kept))
}

// mpuKeys returns the keys of the multipart uploads us.
func mpuKeys(us []types.MultipartUpload) []string {
	keys := make([]string, len(us))
	for i, u := range us {
		keys[i] = aws.ToString(u.Key)
	}
	return keys
}

// failedKeys returns the keys of the multipart uploads in fs.
func failedKeys(fs []abortFailure) []string {
	keys := make([]string, len(fs))
	for i, f := range fs {
		keys[i] = f.key
	}
	return keys
}

// uploadOpenUploads returns the multipart uploads in progress under upload
// uploadID (listOpenUploads), or those orphan's listing found when it is set:
// an upload with no manifest is found by listing them with its objects.
func uploadOpenUploads(ctx context.Context, client s3MultipartAPI, bucket, prefix, uploadID string, orphan *orphanState,
	extra ...string) (*openUploads, error) {
	if orphan != nil {
		return &orphan.open, nil
	}
	open, err := listOpenUploads(ctx, client, bucket, prefix, uploadID, extra...)
	if err != nil {
		return nil, err
	}
	return &open, nil
}

// printOpenUploads lists up to ten of the multipart uploads in us.
func printOpenUploads(bucket string, us []types.MultipartUpload) {
	for i, u := range us {
		if i == 10 {
			termsafe.Printf("   ... and %d more\n", len(us)-10)
			break
		}
		termsafe.Printf("   - s3://%s/%s (started %s)\n", bucket, termsafe.LineFor(termsafe.Stdout(), aws.ToString(u.Key)),
			aws.ToTime(u.Initiated).Format(time.RFC3339))
	}
}

// incompleteDeleteError is delete's error when S3 refused failed of the total
// objects of upload uploadID (#1029).
func incompleteDeleteError(uploadID string, failed, total int) error {
	return fmt.Errorf("deletion incomplete: %d of %d object(s) of upload %s could not be deleted", failed, total, uploadID)
}

// abortRefusedError is delete's error when S3 refused to abort abortFailed of
// the multipart uploads under where, an upload's roots (#1616; mpuPlaces.where,
// #2511 review, I3). Those are aborted before any object is deleted, so
// nothing was.
func abortRefusedError(where string, abortFailed int) error {
	return fmt.Errorf("deletion stopped, nothing was deleted: %d multipart upload(s) under %s could not be aborted, "+
		"so S3 still bills their parts", abortFailed, where)
}

// printDeleteOutcome says how delete's deletes ended: when left of the
// objects weren't deleted, how many, with the first ten of S3's failed keys;
// otherwise that it is done, or, when a version stored while it ran needs
// what it removed (needed, #3139), that the error names it.
func printDeleteOutcome(left int, failed []types.Error, needed error) {
	switch {
	case left > 0:
		termsafe.Printf("\n⚠️  Deletion incomplete: %d object(s) could not be deleted:\n", left)
		for i, e := range failed {
			if i == 10 {
				termsafe.Printf("   ... and %d more\n", len(failed)-10)
				break
			}
			termsafe.Printf("   - %s: %s\n", termsafe.LineFor(termsafe.Stdout(), aws.ToString(e.Key)), aws.ToString(e.Message))
		}
	case needed != nil:
		termsafe.Printf("\n⛔ Deleted, but a version stored while the delete ran may not restore now (the error names it, " +
			"or why it couldn't tell).\n")
	default:
		termsafe.Printf("\n✅ Deletion complete!\n")
	}
}

// printAbortFailures lists up to ten of the multipart uploads delete could
// not abort, with why.
func printAbortFailures(failed []abortFailure) {
	termsafe.Printf("\n⚠️  Deletion stopped: %d multipart upload(s) could not be aborted, so S3 still bills their parts:\n", len(failed))
	for i, f := range failed {
		if i == 10 {
			termsafe.Printf("   ... and %d more\n", len(failed)-10)
			break
		}
		termsafe.Printf("   - %s: %v\n", termsafe.LineFor(termsafe.Stdout(), f.key), f.err)
	}
}

// abortFailure is a multipart upload delete could not abort.
type abortFailure struct {
	key string
	err error
}

// abortOpenUploads aborts the stale multipart uploads delete found under an
// upload (#1616), and returns how many it aborted and those it could not. One
// that is gone already, completed or aborted since it was listed, is neither.
func abortOpenUploads(ctx context.Context, client s3MultipartAPI, bucket string, stale []types.MultipartUpload) (int, []abortFailure) {
	aborted := 0
	var failed []abortFailure
	for _, u := range stale {
		_, err := client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId})
		var gone *types.NoSuchUpload
		switch {
		case err == nil:
			aborted++
		case errors.As(err, &gone):
		default:
			failed = append(failed, abortFailure{key: aws.ToString(u.Key), err: err})
		}
	}
	return aborted, failed
}

// lastPartTime returns when multipart upload u last received a part, or when
// it started if it has none.
func lastPartTime(ctx context.Context, client s3.ListPartsAPIClient, bucket string, u types.MultipartUpload) (time.Time, error) {
	last := aws.ToTime(u.Initiated)
	parts := s3.NewListPartsPaginator(client, &s3.ListPartsInput{Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId})
	for parts.HasMorePages() {
		page, err := parts.NextPage(ctx)
		var gone *types.NoSuchUpload
		if errors.As(err, &gone) {
			return last, nil // completed or aborted since it was listed
		}
		if err != nil {
			return last, fmt.Errorf("list the parts of the multipart upload of s3://%s/%s: %w", bucket, aws.ToString(u.Key), err)
		}
		for _, p := range page.Parts {
			if lm := aws.ToTime(p.LastModified); lm.After(last) {
				last = lm
			}
		}
	}
	return last, nil
}

// refusal returns why upload uploadID, which has no manifest, can't be
// deleted now, or nil (also for a nil st). A run that saves no partial
// manifest shows it is alive only by what it writes, and the manifest it
// writes when it finishes would name objects that are gone. S3's clock is
// used, so a local clock that runs fast can't make a running one look stopped.
// A multipart upload still receiving parts is refused by st.open's refusal,
// which delete checks for every upload (#1616).
func (st *orphanState) refusal(uploadID string) error {
	if st == nil {
		return nil
	}
	const running = "so a sync or upload may still be running, and the manifest it writes would name objects that are gone. " +
		"Make sure it has stopped, and retry once nothing under uploads/%s/ has been written for %s"
	switch {
	case st.manifest:
		return fmt.Errorf("refusing to delete %s: a manifest of it is stored now, so its run saved one while delete ran; "+
			"run delete again", uploadID)
	case st.now.Sub(st.written) < orphanQuietPeriod:
		return fmt.Errorf("refusing to delete %s: it has no manifest, and an object under it was written %s ago, "+
			running, uploadID, max(st.now.Sub(st.written), 0).Round(time.Second), uploadID, orphanQuietPeriod)
	}
	return nil
}

// loadOrphanUpload finds upload uploadID's objects when it has no manifest of
// any kind (#1563): notFound is the manifest read's error, returned as it is
// when nothing is stored under uploads/<id>/ either. The manifest returned
// names nothing: delete finds the objects by listing the upload's own
// prefixes, as it finds the ones an interrupted run's manifest doesn't name
// (#1432), and keeps any another upload names.
func loadOrphanUpload(ctx context.Context, s3Client *s3.Client, bucket, prefix, uploadID string,
	notFound error) (orphanState, *manifest.Manifest, error) {
	st, err := listOrphanState(ctx, s3Client, bucket, prefix, uploadID)
	if errors.As(err, new(*mpuPartsError)) { // #2511 review, I2
		return st, nil, refusedLoad{fmt.Errorf("refusing to delete upload %s: it has no manifest, and %w. Nothing was "+
			"deleted", uploadID, err)}
	}
	if err != nil {
		return st, nil, fmt.Errorf("upload %s has no manifest, and what is stored under it can't be looked for: %w", uploadID, err)
	}
	if st.holdsNothing() {
		return st, nil, notFound
	}
	if st.manifest {
		return st, nil, fmt.Errorf("upload %s had no manifest when delete looked, and has one now: run delete again", uploadID)
	}
	return st, &manifest.Manifest{UploadID: uploadID, Bucket: bucket, Prefix: prefix, CreatedAt: st.oldest}, nil
}

// partialManifestKeys returns every key a partial manifest of upload uploadID
// may have under prefix: plaintext and encrypted, current and legacy location.
func partialManifestKeys(prefix, uploadID string) []string {
	var keys []string
	for _, root := range uploadRoots(prefix, uploadID) {
		keys = append(keys, root+manifest.PartialManifestFileNameGZ, root+manifest.PartialEncryptedManifestFileNameGZ)
	}
	return keys
}

// cleanedUploadRoots returns the roots of upload uploadID under prefix as
// path.Join cleaned it (manifest.CleanedPrefix), where a direct upload before
// v0.52.0 stored its files (#2052): x/y/uploads/<id>/ under x//y, and, for one
// held rooted, /x/y/uploads/<id>/ (rootedDelete.cleanedRoots, #2143). It is
// empty for a prefix path.Join leaves as it is, or cleans to the bucket root.
func cleanedUploadRoots(prefix, uploadID string, rooted *rootedDelete) []string {
	var roots []string
	if c := cleanedUploadRoot(prefix, uploadID); c != "" {
		roots = append(roots, c)
	}
	for _, r := range rooted.cleanedRoots() {
		if !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	return roots
}

// cleanedUploadRoot returns the root of upload uploadID under prefix as
// path.Join cleaned it, x/y/uploads/<id>/ under x//y, where a direct upload
// of a release from v0.31.0 to v0.51.1 stored its files (in its files/ from
// v0.44.0); "" for a prefix path.Join leaves as it is, or cleans to the bucket
// root, and for an ID that isn't one key segment.
func cleanedUploadRoot(prefix, uploadID string) string {
	if c := manifest.CleanedPrefix(prefix); c != "" && manifest.IsUploadIDSegment(uploadID) {
		return manifest.UploadKey(c, uploadID, "")
	}
	return ""
}

// interruptedOutsideRoots returns the roots outside its own uploads/<id>/
// that a delete of interrupted upload uploadID, whose partial manifest m is
// read under prefix, dates the objects of (uploadManifestState.date, the
// #2572 review, I1): for one held rooted, its rooted roots, which it lists
// whole (rooted.listed); each of cleaned, its roots under the prefix
// cleaned (cleanedUploadRoots), that holds one of keys, the keys it deletes;
// and, when readable (its partial manifest is), and it isn't held rooted, its
// root there whenever m may be a direct upload's, one that names no chunk
// (the N3), as a partial manifest saved before the run stored a file names
// none. must says which a delete can't go on without: each it takes an
// object from by key. The last, otherwise, is said not looked at when it
// can't be listed, and nothing there is deleted.
func interruptedOutsideRoots(m *manifest.Manifest, prefix, uploadID string, rooted *rootedDelete, cleaned, keys []string,
	readable bool) (roots []string, must map[string]bool) {
	must = map[string]bool{}
	add := func(r string, needed bool) {
		if !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
		must[r] = must[r] || needed
	}
	for _, r := range rooted.listed() {
		add(r, true)
	}
	for _, r := range cleaned {
		if len(underRoots(keys, []string{r})) > 0 {
			add(r, true)
		}
	}
	if c := cleanedUploadRoot(prefix, uploadID); c != "" && readable && rooted == nil && len(m.Chunks) == 0 && m.TotalChunks == 0 {
		add(c, false)
	}
	return roots, must
}

// cleanedNotLookedAt is the plan's line for root, an interrupted upload's
// root under prefix as path.Join cleaned it (cleanedUploadRoot), in bucket,
// that a delete doesn't look under, and why (the #2572 review, N3): where a
// direct run of a release before v0.52.0 stores its files, whose partial
// manifest names none of them before the run has stored one.
func cleanedNotLookedAt(bucket, prefix, root, why string) string {
	return fmt.Sprintf("⚠️ Not looked at:    s3://%s/%s, where a direct upload of a release from v0.31.0 to v0.51.1 to "+
		"s3://%s/%s stored its files: %s, so what is there isn't deleted. If it holds this upload's files, remove them "+
		"by hand (%s)\n", bucket, root, bucket, manifest.NormalizePrefix(prefix), why, pipeline.StrayPrefixRemovalGuide)
}

// cleanedOpenUploads lists the multipart uploads open under root, an
// interrupted upload's root under the prefix as path.Join cleaned it
// (cleanedUploadRoot), where a direct run before v0.52.0 stores a large file
// by multipart upload (the #2572 review, I1). One receiving parts is such a
// run still storing it, and refuses the delete (openUploads.refusal); a
// stale one is aborted with the upload unless it may be another upload's,
// kept (keepOthersOpen, by m, the upload's manifest).
func cleanedOpenUploads(ctx context.Context, client s3MultipartAPI, stored *manifest.StoredUploads, m *manifest.Manifest,
	bucket, root string) (open openUploads, kept []types.MultipartUpload, err error) {
	open, _, err = listOpenUploadsUnder(ctx, client, bucket, []string{root}, "")
	if err != nil {
		return open, nil, err
	}
	kept, err = keepOthersOpen(ctx, stored, m, []string{root}, &open)
	return open, kept, err
}

// keepOthersOpen takes out of open's stale multipart uploads, and returns,
// those under one of roots that may be another upload's, which a delete
// leaves open. roots are an upload's roots under its prefix as path.Join
// cleaned it (cleanedUploadRoots), x/y/uploads/<id>/, and /x/y/uploads/<id>/
// for one held rooted: each is in the uploads/ tree of the prefix it was
// cleaned to, another dataset's. A stale one there is aborted only when a
// resume's sweep would delete an object at its key (manifest.LeftoverFree):
// where the files of m, the upload's manifest, are stored there
// (filesRootOf), under a key with no ".", ".." or empty segment there, in
// no upload root that holds an upload's manifest, and in none below the
// upload's own. One in such a root below, which the sweep aborts, is kept
// too, as the object beside it is (the #2574 review, F1 and N-a). One under
// no root of roots stays stale. A root whose manifests can't be checked is
// an error, as it is for an object there (deletablePriors).
func keepOthersOpen(ctx context.Context, stored *manifest.StoredUploads, m *manifest.Manifest, roots []string,
	open *openUploads) (kept []types.MultipartUpload, err error) {
	var stale []types.MultipartUpload
	for _, u := range open.stale {
		key := aws.ToString(u.Key)
		i := slices.IndexFunc(roots, func(r string) bool { return strings.HasPrefix(key, r) })
		if i < 0 {
			stale = append(stale, u)
			continue
		}
		fate, err := manifest.CleanedLeftoverOf(ctx, stored, filesRootOf(m, roots[i]), key)
		switch {
		case err != nil:
			return nil, fmt.Errorf("check whether another upload stores %s: %w", key, err)
		case fate == manifest.LeftoverFree:
			stale = append(stale, u)
		default:
			kept = append(kept, u)
		}
	}
	open.stale = stale
	return kept, nil
}

// filesRootOf returns where under root, one of its roots under its prefix as
// path.Join cleaned it, direct upload m's files are stored, by the keys m
// records (the #2574 review, N-b): root itself when m names a file directly
// under it, as a release from v0.31.0 to v0.43.x stored one, at
// x/y/uploads/<id>/<path>, and its files/ otherwise, where a release from
// v0.44.0 to v0.51.1 stored them. A manifest that names no file there, as a
// partial one saved before its run stored one doesn't, gets files/, which
// takes less.
func filesRootOf(m *manifest.Manifest, root string) string {
	files := root + "files/"
	if m == nil {
		return files
	}
	for _, f := range m.Files {
		if strings.HasPrefix(f.S3Key, root) && !strings.HasPrefix(f.S3Key, files) {
			return root
		}
	}
	return files
}

// printKeptOpen names on w kept, the stale multipart uploads under roots, in
// bucket, that a delete leaves open (keepOthersOpen), by the root each is
// under.
func printKeptOpen(w io.Writer, bucket string, roots []string, kept []types.MultipartUpload) {
	for _, root := range roots {
		under := underRoots(mpuKeys(kept), []string{root})
		if len(under) == 0 {
			continue
		}
		_, _ = fmt.Fprintf(w, "⚠️ Not aborted:      %d multipart upload(s) under s3://%s/%s that may be another upload's: "+
			"one in an upload root below this upload's there, or in one that holds an upload's manifest, or at a key "+
			"outside its files/ or with a \".\", \"..\" or empty segment there; S3 bills their parts until they are "+
			"aborted\n", len(under), bucket, root)
		listObjectURLs(w, bucket, under)
	}
}

// printKeptUnderCleanedRoots names on w which of kept, the objects at prior
// keys a delete keeps (deletablePriors), are under roots, an interrupted
// upload's roots under the prefix as path.Join cleaned it
// (cleanedUploadRoots), and why (the #2572 review, N4), and returns the
// others, for printCleanedCopies: the copies of its files a resume kept,
// copies, which it names, and those at other prior keys. One in an upload
// root below the upload's own there, or of own (uploadOwnObjectKeys), was
// said to be at an earlier release's key, "such as a copy at the bucket
// root". #2988 review, round 5: each line is marked ⚠️, as each may be the
// upload's own.
func printKeptUnderCleanedRoots(w io.Writer, bucket string, roots, kept []string, own, copies map[string]bool) (rest []string) {
	var nested, shaped, held []string
	for _, k := range kept {
		_, copied := copies[k]
		under := underRoots([]string{k}, roots)
		switch {
		case copied || len(under) == 0:
			rest = append(rest, k)
		case slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(k, r) && manifest.InUploadRootBelow(r, k) }):
			nested = append(nested, k)
		case own[k]:
			shaped = append(shaped, k)
		default:
			held = append(held, k)
		}
	}
	at := func(keys []string) string {
		var urls []string
		for _, r := range roots {
			if len(underRoots(keys, []string{r})) > 0 {
				urls = append(urls, "s3://"+bucket+"/"+r)
			}
		}
		return strings.Join(urls, " and ")
	}
	if n := len(nested); n > 0 {
		_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d object(s) under %s, each in an upload root below this upload's there, "+
			"so it may be another upload's: one stored at a prefix inside the files/ folder, with its manifest under another "+
			"spelling of that prefix, which S3 keys apart. Or it is a file of this upload's, from under a source directory "+
			"named uploads/, as in wp-content/uploads/2024/05/: if no upload is stored at that prefix, you can delete it\n",
			n, at(nested))
		listObjectURLs(w, bucket, nested)
	}
	if n := len(shaped); n > 0 {
		_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d object(s) under %s at keys shaped like an upload's chunk or manifest; "+
			"not deleted, since each may be the object of an upload stored there that has not saved its manifest yet\n",
			n, at(shaped))
		listObjectURLs(w, bucket, shaped)
	}
	if n := len(held); n > 0 {
		_, _ = fmt.Fprintf(w, "⚠️ Kept:             %d object(s) under %s; not deleted, since an upload's manifest is stored "+
			"in an upload root each is in, so it may be that upload's\n", n, at(held))
		listObjectURLs(w, bucket, held)
	}
	return rest
}

// partialDataKeys returns the keys of keys, the data objects of m, the partial
// manifest of an interrupted upload, read from prefix (uploadObjectKeys), that
// its delete takes: those under roots, its own (#1534), and its files under
// cleaned, its roots under the prefix as path.Join cleaned it
// (cleanedUploadRoots). #2568: those are where a direct upload before v0.52.0
// stored them, each at a key the partial manifest records
// (manifest.ObjectKeys.InCleanedPrefix), or at the copy of a file a resume
// kept (uploadCleanedCopies, #2126). Taken from under its own roots alone,
// they were left, stored and billed, and the delete said it was complete. A
// delete takes them as it takes a final manifest's, as objects at a prior key
// (uploadPriorKeys, #2088 review H1): only when no upload's manifest is
// stored in a root each is in (deletablePriors).
func partialDataKeys(m *manifest.Manifest, prefix string, keys, roots, cleaned []string) []string {
	at := manifest.NewObjectKeys(m, prefix)
	copies := uploadCleanedCopies(m, prefix)
	return slices.DeleteFunc(slices.Clone(keys), func(k string) bool {
		if len(underRoots([]string{k}, roots)) > 0 {
			return false
		}
		_, copied := copies[k]
		file := at.InCleanedPrefix(k) || copied
		return !file || len(underRoots([]string{k}, cleaned)) == 0
	})
}

// cleanedLeftovers returns the objects in listed under root, an interrupted
// upload's files/ root under the prefix as path.Join cleaned it
// (manifest.CleanedFilesRoot), that aren't among keys, the keys it deletes,
// and that a resume's sweep takes there (manifest.IsCleanedLeftover, #2113):
// the files a direct run before v0.52.0 stored there after it last saved its
// partial manifest, which names none of them (#2568). The resume deletes
// them, by the rule it binds a key there by (#2111); a delete that took only
// the files the partial manifest names left them billed, named by nothing.
// It is nil for root "".
func cleanedLeftovers(listed existingSet, root string, keys []string) []string {
	if root == "" {
		return nil
	}
	return slices.DeleteFunc(unlistedObjectsIn(listed, []string{root}, keys), func(k string) bool {
		return !manifest.IsCleanedLeftover(root, k)
	})
}

// printCleanedFiles names on w the objects of deleting, the data objects a
// delete is to delete, that are the upload's files where a direct upload
// before v0.52.0 stored them, under the prefix as path.Join cleaned it, which
// are under none of its roots (#2568): those its manifest records there
// (manifest.ObjectKeys.InCleanedPrefix, with at), and those of left, the
// objects in an interrupted upload's files/ root there, leftRoot, that its
// partial manifest doesn't name (cleanedLeftovers).
func printCleanedFiles(w io.Writer, bucket string, at *manifest.ObjectKeys, deleting, left []string, leftRoot string) {
	var files, unnamed []string
	for _, k := range deleting {
		switch {
		case slices.Contains(left, k):
			unnamed = append(unnamed, k)
		case at.InCleanedPrefix(k):
			files = append(files, k)
		}
	}
	list := func(keys []string) {
		for i, k := range keys {
			if i == 10 {
				_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(keys)-10)
				break
			}
			_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, termsafe.LineFor(w, k))
		}
	}
	if n := len(files); n > 0 {
		_, _ = fmt.Fprintf(w, "   Collapsed prefix: %d %s of this upload where a direct upload before v0.52.0 stored %s, under "+
			"the prefix with its // or . or .. collapsed; to be deleted with it\n", n, plural(n, "file", "files"),
			plural(n, "it", "them"))
		list(files)
	}
	if n := len(unnamed); n > 0 {
		_, _ = fmt.Fprintf(w, "   Not in manifest:  %d object(s) under s3://%s/%s the partial manifest doesn't name, where a "+
			"direct upload of a release from v0.44.0 to v0.51.1 stored this upload's files: files its run stored there "+
			"after it last saved the partial manifest; deleted with it, by the rule a resume deletes them by\n", n, bucket,
			leftRoot)
		list(unnamed)
	}
}

// underRoots returns the keys that are under one of roots, in order: an
// upload's own uploads/<id>/ (uploadRoots), and, for one held rooted,
// /p/uploads/<id>/ (rootedDelete.sweepRoots, #2141).
func underRoots(keys, roots []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		for _, root := range roots {
			if strings.HasPrefix(k, root) {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// isPartialManifestName reports whether name, an object name inside an
// upload, is one of its partial manifest's names.
func isPartialManifestName(name string) bool {
	return name == manifest.PartialManifestFileNameGZ || name == manifest.PartialEncryptedManifestFileNameGZ
}

// liveWriterWarning is what delete says when a fleet writer is building on
// upload uploadID (#1561): the writer's heartbeat, checked in within the
// threshold fleet monitor judges it by, its default (fleet.DefaultStaleThreshold)
// or twice the cycle the heartbeat reports when that is longer
// (WriterStatus.StaleThreshold, #1663), names the upload
// as a source's head_upload_id, the version its next cycle builds on. A
// fleet writer's uploads are under its own prefix, [BASE/]writers/<id>, with
// its heartbeat, so only a delete under such a prefix looks. "" when there is
// nothing to say: not a writer's prefix, no heartbeat, a stale one, one that
// names another upload, or one from before head_upload_id.
//
// It is written to w, with the host and the paths the heartbeat records as
// termsafe.LineFor writes them there (#3054).
func liveWriterWarning(ctx context.Context, w io.Writer, client writerStatusAPI, bucket, prefix, uploadID string,
	now time.Time) string {
	id, ok := fleet.WriterIDFromPrefix(prefix)
	if !ok {
		return ""
	}
	st, found, err := fleet.ReadWriterStatus(ctx, client, bucket, prefix)
	switch {
	case err != nil:
		return fmt.Sprintf("\n⚠️  Couldn't read writer %s's heartbeat, so it isn't known whether the writer uses this upload: %v\n", id, err)
	case !found:
		return ""
	}
	// A writer signed with scan_interval: 6h checks in every 6h; judged by
	// the 2h default alone, it went unmentioned for most of its cycle.
	age := st.Age(now)
	if age > st.StaleThreshold(fleet.DefaultStaleThreshold) {
		return ""
	}
	var paths []string
	for _, s := range st.Sources {
		if s.HeadUploadID == uploadID {
			paths = append(paths, s.Path)
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return fmt.Sprintf("\n⚠️  Writer %s (host %s) checked in %s ago, building on this upload: it is the newest version of "+
		"the writer's backup of %s.\n   Stop the writer before deleting it. A writer that keeps running finds the "+
		"upload gone at its next cycle and doesn't build on it; one that can't read its manifests uploads that "+
		"source again in full.\n", id, termsafe.LineFor(w, orDash(st.Hostname)), humanizeAge(age), linesFor(w, paths))
}

// writerStatusAPI is the S3 calls liveWriterWarning reads a writer's
// heartbeat with (fleet.ReadWriterStatus); *s3.Client satisfies it.
type writerStatusAPI interface {
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// isFinalManifestName reports whether name, an object name inside an upload,
// is one of its final manifest's names (not a partial manifest or a data file).
func isFinalManifestName(name string) bool {
	switch name {
	case manifest.ManifestFileNameGZ, manifest.ManifestFileName,
		manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName:
		return true
	}
	return false
}

// listUploadManifestsChecked returns the readable manifests under prefix, plus
// the uploads whose manifest exists but couldn't be read (#919). A delete that
// decides it's safe from the readable set alone can strand a version it
// couldn't read: throttling, a 403, an oversized object, or a KMS denial made the
// guard skip a dependent version, and the delete then removed chunks it needs.
// An upload with no final manifest at all (only a partial) is not unreadable.
//
// #1012: it lists the normalized uploads prefix and the legacy one (a bucket
// root's "/uploads/", a "p/" prefix's "p//uploads/"), and takes the upload ID
// from the segment right after the list prefix. Listing one location only hid
// every version stored at the other from the delete guard, and finding the ID
// by the first "uploads" segment misparsed a prefix that has one of its own.
func listUploadManifestsChecked(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string) ([]*manifest.Manifest, []unreadableManifest, error) {
	manifests, unreadable, _, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
	return manifests, unreadable, err
}

// listUploadManifestSources is listUploadManifestsChecked, and also returns,
// by upload ID, the object each manifest was read from, with its ETag.
func listUploadManifestSources(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string) ([]*manifest.Manifest,
	[]unreadableManifest, map[string]manifest.ManifestSource, error) {
	ids, _, err := listUploadIDs(ctx, s3Client, bucket, prefix)
	if err != nil {
		return nil, nil, nil, err
	}
	manifests, unreadable, sources := readFinalManifestSources(ctx, s3Client, kmsClient, bucket, prefix, ids)
	return manifests, dropDataFilesAtManifestKeys(bucket, prefix, manifests, unreadable), sources, nil
}

// listUploadIDs returns the IDs of the uploads under prefix that have a final
// manifest object, and of those that have only a partial one: interrupted
// uploads, which resume finishes (#1625). Each is in list order. It lists the
// locations listUploadManifestsChecked describes.
func listUploadIDs(ctx context.Context, s3Client *s3.Client, bucket, prefix string) (final, interrupted []string, err error) {
	seen := make(map[string]bool)
	partial := make(map[string]bool)
	var partialOrder []string
	for _, listPrefix := range manifest.UploadsPrefixes(prefix) {
		paginator := s3list.NewListObjectsV2Paginator(s3Client, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket),
			Prefix: aws.String(listPrefix),
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to list uploads: %w", err)
			}
			for _, obj := range page.Contents {
				// Only final manifest objects tell us an upload's identity and
				// chain: plaintext and encrypted, compressed or not.
				id, name, ok := manifest.UploadIDFromKey(listPrefix, aws.ToString(obj.Key))
				switch {
				case !ok:
				case isFinalManifestName(name) && !seen[id]:
					seen[id] = true
					final = append(final, id)
				case isPartialManifestName(name) && !partial[id]:
					partial[id] = true
					partialOrder = append(partialOrder, id)
				}
			}
		}
	}
	for _, id := range partialOrder {
		if !seen[id] {
			interrupted = append(interrupted, id)
		}
	}
	return final, interrupted, nil
}

// readFinalManifestSources reads the final manifest of each upload in ids,
// and returns, by upload ID, the object each was read from, with its ETag.
// An upload whose manifest is gone by then is left out; one whose manifest
// can't be read is unreadable (#919).
func readFinalManifestSources(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string,
	ids []string) ([]*manifest.Manifest, []unreadableManifest, map[string]manifest.ManifestSource) {
	var manifests []*manifest.Manifest
	var unreadable []unreadableManifest
	sources := make(map[string]manifest.ManifestSource, len(ids))
	for _, id := range ids {
		m, src, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, id, manifest.DownloadOptions{ETag: true})
		if err != nil {
			if !manifest.IsNotFound(err) {
				unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: err})
			}
			continue
		}
		manifests = append(manifests, m)
		sources[id] = src
	}
	return manifests, unreadable, sources
}

// readPartialManifests reads the partial manifest of each interrupted upload
// in ids (listUploadIDs), as resume would (#1625). An upload whose partial
// manifest is gone by then is left out; one whose partial manifest can't be
// read is unreadable. So is one whose partial manifest records another upload
// ID, a copy or a move, as a final manifest that does is (#1426): read as the
// upload it records, it was skipped as the upload being deleted, or took that
// upload's place among the dependents.
func readPartialManifests(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string,
	ids []string) ([]*manifest.Manifest, []unreadableManifest) {
	var manifests []*manifest.Manifest
	var unreadable []unreadableManifest
	for _, id := range ids {
		m, err := manifest.DownloadPartialManifestFromS3WithDecryption(ctx, s3Client, kmsClient, bucket, prefix, id)
		if err != nil {
			if !manifest.IsNotFound(err) {
				unreadable = append(unreadable, unreadableManifest{UploadID: id, Err: err})
			}
			continue
		}
		if m.UploadID != id {
			unreadable = append(unreadable, unreadableManifest{UploadID: id,
				Err: &manifest.UploadIDMismatchError{Requested: id, Recorded: m.UploadID}, Prefix: m.Prefix})
			continue
		}
		manifests = append(manifests, m)
	}
	return manifests, unreadable
}

// unreadablePartialsRefusal is prune's refusal for the interrupted uploads
// under prefix whose partial manifests readPartialManifests couldn't read,
// naming for each the delete that removes it (#1714 review). No flag of
// prune's skips one, so until it is fixed or deleted it stops every prune
// there. A partial manifest that records another upload ID was copied or
// moved here, and delete removes only the copy's own objects with
// --allow-relocated; any other is deleted, every object under its
// uploads/<id>/, with --allow-unreadable.
//
// #2511 review 2, S2: delete refuses a copy whose partial manifest records
// this prefix with a leading slash, "/p" (namesOthersRootedRoots, #2514), so
// for that one it names the removal by hand that delete's refusal names.
// #2577: and says, as that refusal does, that a release before v0.52.0
// stored the original's objects there.
//
// #3054: each upload ID, the one a partial manifest records, an error and a
// command are written as termsafe.LineFor writes them to stderr, so a row
// is one line.
func unreadablePartialsRefusal(bucket, prefix string, unreadable []unreadableManifest) error {
	w := termsafe.Stderr()
	line := func(s string) string { return termsafe.LineFor(w, s) }
	var b strings.Builder
	for _, u := range unreadable {
		url, id := uploadURL(bucket, prefix, u.UploadID), line(u.UploadID)
		var mismatch *manifest.UploadIDMismatchError
		if errors.As(u.Err, &mismatch) && namesOthersRootedRoots(mismatch.Recorded, u.Prefix, prefix, u.UploadID) {
			recorded := line(mismatch.Recorded)
			_, _ = fmt.Fprintf(&b, "\n  - %s: its partial manifest records upload %s and the prefix %q, so it is a copy of "+
				"upload %s, and its keys name that upload's objects, which may be under s3://%s/%s, where a release "+
				"before v0.52.0 stored them: `cargoship delete` refuses it (#2514). %s.", id, recorded, u.Prefix,
				recorded, bucket, line(recordedRootedRoot(u.Prefix, mismatch.Recorded)),
				rootedCopyRemedy(bucket, prefix, u.UploadID, mismatch.Recorded))
			continue
		}
		if errors.As(u.Err, &mismatch) {
			_, _ = fmt.Fprintf(&b, "\n  - %s: its partial manifest records upload %s, so it was copied or moved here. "+
				"Delete the copy: `cargoship delete %s --allow-relocated` removes only the objects under its own uploads/%s/.",
				id, line(mismatch.Recorded), line(shellArg(url)), id)
			continue
		}
		_, _ = fmt.Fprintf(&b, "\n  - %s: %s. Fix the access (s3:GetObject, or kms:Decrypt on its key) and run prune "+
			"again, or, if the upload is abandoned, delete it: `cargoship delete %s --allow-unreadable` removes every "+
			"object under its uploads/%s/.", id, line(fmt.Sprint(u.Err)), line(shellArg(url)), id)
	}
	return fmt.Errorf("refusing to prune: %d interrupted upload(s)' partial manifest(s) could not be read, so whether one "+
		"builds on a version this prune removes can't be ruled out:%s", len(unreadable), b.String())
}

// dropDataFilesAtManifestKeys returns unreadable without the entries whose
// object is a file a readable manifest names (#1021, #1426).
//
// Before #1020 a direct upload stored a root-level source file at
// uploads/<id>/<relpath>, so a file named manifest.json sat at the pruned
// version's uncompressed-manifest key, and prune keeps it while a kept version
// still names it. Read as that version's manifest, it records no upload ID, so
// the upload-ID check (#1426) refused it, and every dataset command then
// refused to pick a HEAD (#1428). An object a readable manifest names as one
// of its files is that file, not an unreadable version; anything else stays
// unreadable.
func dropDataFilesAtManifestKeys(bucket, prefix string, manifests []*manifest.Manifest, unreadable []unreadableManifest) []unreadableManifest {
	if len(unreadable) == 0 {
		return unreadable
	}
	fileObjects := make(map[string]bool)
	for _, m := range manifests {
		at := manifest.NewObjectKeys(m, prefix)
		for _, f := range m.Files {
			if f.S3Key != "" {
				fileObjects["s3://"+bucket+"/"+at.Key(f.S3Key)] = true
			}
		}
	}
	kept := make([]unreadableManifest, 0, len(unreadable))
	for _, u := range unreadable {
		var mismatch *manifest.UploadIDMismatchError
		if errors.As(u.Err, &mismatch) && fileObjects[mismatch.Location] {
			continue
		}
		kept = append(kept, u)
	}
	return kept
}

// misbalancedTarget says whether delete's guard of the files a balance before
// v0.52.0 moved checks m, the manifest of the upload it deletes, read from
// bucket and prefix as src, and, when it is a copy, how (copiedUpload): a
// copy's check warns only, as balance --repair refuses a copy, and no flag
// would get a refusal past (#2432). An interrupted upload, and one that saved
// no manifest, were balanced by no release, so neither is checked.
func misbalancedTarget(m *manifest.Manifest, src manifest.ManifestSource, interrupted, orphan bool,
	bucket, prefix string) (check bool, copied string) {
	if interrupted || orphan {
		return false, ""
	}
	return true, copiedUpload(m, src.RelocatedFrom, bucket, prefix)
}
