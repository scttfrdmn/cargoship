package cmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// NewDatasetCmd creates the 'dataset' command group for inspecting the version
// history that incremental `sync` builds (Issue #521). A dataset is a chain of
// manifests linked by PreviousManifestID; DatasetID names the chain (see
// manifest.DatasetIDOf), and each upload is one version.
func NewDatasetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dataset",
		Short: "Inspect dataset versions (incremental sync history)",
		Long: `Inspect and manage the version history that incremental sync builds under an S3 prefix.

A "dataset" is a chain of manifests linked by their previous-manifest reference;
each 'cargoship sync' adds a version. 'list', 'versions', and 'diff' are
read-only; 'prune' performs destructive, irreversible garbage collection.`,
	}
	cmd.AddCommand(newDatasetListCmd(), newDatasetVersionsCmd(), newDatasetDiffCmd(), newDatasetPruneCmd())
	return cmd
}

func newDatasetPruneCmd() *cobra.Command {
	var region, datasetID string
	var kmsKeyIDs []string
	var keepLast int
	var dryRun, force, allowMixed, allowDropping, acceptUnresolved, trustPlaintext, allowOutside, allowNested bool
	var trustKeys pruneDataKeys // #2657
	cmd := &cobra.Command{
		Use:   "prune S3_URL --dataset-id ID --keep-last N",
		Short: "Delete old versions of a dataset, keeping the newest N (garbage collection)",
		Long: `Reclaim storage by deleting old versions of a dataset, keeping the newest N.

Only objects no kept version still references are removed. Each kept version
whose parent is pruned (the oldest kept version, or the oldest of each branch
when the dataset has forked) is first rewritten self-contained (compaction) so
the pruned versions' manifests can be removed without breaking it; the original
is backed up to a ".pre-compact.bak" object first, and the rewrite is verified
before anything is deleted.

The compaction reads the version and the versions it builds on again, and
stores the rewrite only if the version's manifest is still the one it read (an
S3 conditional write). Once it is stored, it checks the versions it builds on
again. When another command, such as balance, rewrote one of them meanwhile,
the compaction isn't stored, or is undone, and its backup removed; when a
version the undone one builds on again was removed meanwhile, the compaction
is stored again if every object it names is stored, and otherwise the error
names that version, and the backup is kept. When another command, such as
delete, removed one before the check, the compaction stands: it is then the
only manifest that names what that version stored. When the check fails, the
compaction and its backup are kept, and the error names the backup to store
again if one was rewritten, once the manifest there is checked to be still
the compaction, by the ETag (or SHA-256) it gives; when the undo of one fails
because another command stored its manifest there, or removed the version,
it says not to. Each way prune deletes nothing and exits 1, saying to run it
again.

The compaction is stored at the version's normalized key, with its backup
beside it, and a manifest of the version that a release before v0.44.0 stored
under the prefix given with a trailing slash is removed, as balance removes
it. A manifest another command, such as balance, stores over the compaction
meanwhile is kept, and so is the backup, and prune exits 1. The backup is
stored only where there is none, so a version with a backup beside it isn't
compacted, and prune exits 1: another prune is compacting it, or one left
the backup. If no prune is running, the error says to delete it: the
version's manifest still builds on the version before it, so the backup
marks no compaction. Every message about a backup gives that one rule: a
backup beside a compaction (no previous_manifest_id) is kept, marked
checked, and one beside a manifest that builds on the version before it is
deleted. Once its check finds the compaction good, it records that on the
backup. Until then the prune that made it may still undo the compaction, and
when the check or the undo fails the backup may be the version as it was. So
a version whose backup doesn't record its check builds on the backup's
versions too: another prune keeps them, warns on stderr with the backup and
its LastModified, and exits 1 once it is done. A backup a release before
v0.52.0 made records nothing. Prune reads the HEAD of the backup at each of
the two keys a self-contained kept version's manifest may have, and its GET
only when it records no check. A version another prune compacted meanwhile
isn't compacted again.

The compaction also checks, in each version it merges, as stored, the files a
balance of a release from v0.31.0 to v0.51.1 moved (#1940), by when each was
balanced against its version's compaction and by its chunk's mark, reading no
chunk's data. When each such file the rewrite keeps is cleared, or is in a
version already marked checked, the rewrite is marked checked
(rebalance_check), so verify --deep doesn't check those files again. For a
version with such files, this costs two HEADs, and a GET of each one stored,
of the backup beside each upload their chunks are under (none for an
incremental version that names only its own chunks), and a HEAD of each such
chunk the order doesn't clear. A check that can't run warns on stderr, and the
rewrite isn't marked.

Before that, in a dry run too, prune checks each version it removes or
compacts as verify --deep does, and refuses (exit 1, nothing changed) when one
holds such a file that verify --deep fails, as MISBALANCED or UNRESOLVED
(#1940): merging it, or removing its version, deletes the chunks a repair or
a check of it reads. Restore any archived chunk the check names first. Then
repair the version with balance --repair, or accept its files with balance
--repair --execute --accept-unresolved, and prune again. It also refuses a
version holding a file whose order can't be told (ORDER UNKNOWN), unless
--accept-unresolved: the compaction that merges it then records it as
unresolved, and verify --deep keeps reporting it (#2432). A version the prune
keeps is checked too, of the files a balance of a version it removes moved,
whose original chunks it deletes. A copy, a version read from a bucket or a
prefix other than the one it records, which balance --repair refuses, is
checked, and refused for any such file, unless --accept-unresolved, which
accepts them, MISBALANCED and UNRESOLVED ones too: merging one deletes its
original chunk in the copy's bucket, which holds its own bytes, the only
copy of them once the dataset was moved there. A compaction that can't
record the files accepted as unresolved isn't done, and the prune deletes
nothing. A check that can't run refuses the prune. A check
costs requests only for a version with such files, as in verify --deep: the
HEADs and GETs of the backups above, a HEAD of each such file's chunk for its
mark, and GETs of chunk data only for the files the order and the mark don't
clear, which in a dry run too can cost retrieval fees (STANDARD_IA,
GLACIER_IR). A prune that keeps being refused, on a schedule, pays them each
run. The compaction's own check reuses these reads. A release before v0.54.0
doesn't check.

Before it plans anything, in a dry run too, prune judges each version it
keeps, and the versions each builds on, as a read of it does and as sync
judges the chain it builds on, by how their manifests and data are stored
(https://github.com/scttfrdmn/cargoship/issues/2614): a plaintext manifest
of data under a KMS key must be stored under that key, as CargoShip has
stored one since v0.44.0. When a version isn't trusted, prune changes
nothing and exits 1: someone who may write to the bucket but not use the key
may have planted it, to have prune delete the data of the files it records
deleted. --trust-plaintext-manifest prunes it anyway, as readers read it with
that flag. Each version costs a HEAD or two, once a run, and each version
prune compacts a few more, before it plans and again before it stores: of up
to three of the objects its compaction names in each upload root, or of each
version's at the prefix root, and of the object that shows how to store the
compaction. The compaction reads the chain again before it stores anything,
and judges it again unless each manifest is the object judged, by its ETag:
only then does it HEAD again what the judgment of the chain HEADs. Either way
it HEADs again, just before it stores, the objects above: those the
compaction names, and the one that shows how to store it. It is stored under
the KMS key of the data a read of it judges it by, or, when none of its data
is under one, as its manifest is stored, with that object's algorithm and
Bucket Key setting: not the key the manifest's content records, which
whoever wrote it chose. Where none of the data it names is found under a KMS
key, none found and none named too, and that manifest is under a key that is
none of the operator's: those --kms-key-id names (repeatable, or
comma-separated), the config file's storage.kms_key_id, and the bucket's
default encryption's, prune refuses, exit 1, before it stores anything, in
a dry run too, and names the key: only whoever stored that manifest vouches
for that key, and the compaction and its backup could be read only while
that key's owner let you (#2697). So it refuses, too, to store the backup of
the version's manifest, stored as that manifest is, under a key none of the
compaction's data is under, unless the operator vouches for it. After a
change of key, as when sync --kms-key-id names a new key while
storage.kms_key_id still names the old, prune so refuses a version with no
data of its own, as a deletion-only sync writes, stored under the new key
over data under the old: vouch for the new key with --kms-key-id, or set
storage.kms_key_id to it. It reads
the bucket's default encryption then (s3:GetEncryptionConfiguration), and
resolves an alias with kms:DescribeKey, or, where that fails, by a data
key generated under it (kms:GenerateDataKey, which a store under the key
takes anyway), as sync does; the AWS managed key alias/aws/s3, a bucket's
default with no key named, resolves by kms:DescribeKey alone. A read of the
default that fails other than by S3's refusal, as a throttle past the SDK's
retries, is the run's error, exit 1, and refuses no key, and so is a resolve
of an alias that fails other than by KMS's answer about the key (not found,
access denied, a key state or key store that refuses it, or a request KMS
rejects as invalid), as a throttle, a 5xx, an expired login or a TLS error
does, where no other key vouches. That data is
the compaction's own, under its upload's root, which vouches for the older
versions' data under another key. That key, the key of the data a read
judges the compaction by, is taken only where the base of the chain, the
version it is built from, shows its data under it too, or the operator
vouches for it, as above, or --trust-manifest-key names it: a version
planted over the dataset by anyone who may store an object under the
prefix, with its own data and its manifest under a key of theirs the
operator may use, had the compaction and its backup stored under that key
(#2752). Prune refuses otherwise, exit 1, before it changes anything, in a
dry run too, naming the key, the version and its chain's base. After sync
--kms-key-id names a new key without --force, or moves a dataset into KMS,
the next prune that compacts needs that key named once, by --kms-key-id or
--trust-manifest-key: the compaction is then its chain's base. A compaction with no data of its own under a KMS key, as one of
a version a deletion-only sync wrote, vouches for none, and a read judges
each object by the key it is stored under, so prune refuses one over data
under more than one key, as after a change of key: write a full version
(sync --force) first. The backup of the version's manifest, and an undo of a
compaction, store it as it was stored when prune read it. A prune that can't
tell how to store a compaction, as when the data that shows its key was
stored over since its manifest, or, where the compaction is stored as its
manifest is, that manifest is stored otherwise than when prune read it to
back it up, or can't store it under one key, refuses before it stores
anything, in a dry run too, exit 1. The data a compaction
is judged by is what it names, not what a version superseded. A flag's
effect is per run, and never launders: the compaction of a chain
--trust-plaintext-manifest let a version of through, an older one too, is
stored as that version's manifest was, never under a key of its data, so a
read without the flag refuses it as before; over data under more than one key
too, which prune refuses without the flag. Where that manifest is under the
key, or one of the keys, of the compaction's data, or one that can't be shown
(data stored over, or a HEAD S3 refused), the compaction is stored with
SSE-S3; where S3 reports no encryption for it, or a HEAD fails otherwise,
prune refuses, exit 1, in a dry run too. Where that manifest, or the
version's own, which its backup is stored as, is under a key none of the
data is under, or the key of the data can't be shown, prune refuses as above
unless the operator vouches for that key. Each object a compaction is judged
by is judged by S3's date of it, as a version's own data is: one stored over
since its version's manifest shows no key.

Nor does prune, in a dry run too, delete the data of a version it removes
that no version it keeps builds on, where that data is under a KMS key that a
chain it keeps doesn't show: none of the data of any of its versions is
found under that key (https://github.com/scttfrdmn/cargoship/issues/2657). A full version planted
at the head, naming no files or files outside KMS, is a plaintext manifest a
read can't tell from a genuine one, and took a --keep-last slot, so prune
deleted the data of every version below it. It refuses instead, exit 1,
before it changes anything, naming both versions and both keys. After a
genuine key rotation (sync --force --kms-key-id naming a new key), pass
--trust-manifest-key with the new key's ARN or ID; after a move of the
dataset's data out of KMS, --trust-manifest-key none. The flag is this run's
word alone and stores nothing differently. --kms-key-id, the keys a
compaction may be stored under (#2697), vouches for none of this. A version
a kept version builds on, as after sync --kms-key-id naming a new key
without --force, is judged in that version's chain, as above, and isn't
asked, and data a version it keeps names, which it keeps, refuses nothing.
Data that only another dataset's manifest under the prefix names, which
prune keeps too, is judged as if deleted: prune asks that manifest again only
once it has compacted, by when one stored over meanwhile may name nothing. So
when a dataset shares data with another, as after an earlier prune split one
in two (#1022), and the kept versions show another key, the prune needs
--trust-manifest-key. Each key is the one S3 reports the data stored under:
a HEAD or two of the data prune deletes of each removed version that no
kept version builds on, in each upload root that data is in, whatever its
manifest records, up to 16 at once, which takes s3:GetObject on that data. Where that HEAD fails, for any
reason, as S3 refuses it without s3:GetObject, or the data was stored over
since its manifest, the key the removed version's manifest records is
taken: the failure alone neither refuses the prune nor ends it, and prune
warns on stderr with how many versions it took so. Without s3:GetObject on
the data, the check reads only the manifests' records, which anyone who may
store an object under the prefix can rewrite: grant s3:GetObject on the
data for it to see the data's keys. Where a HEAD fails so of a kept
version's data, which key it is under can't be seen, and the key its
manifest records is its writer's word: prune refuses unless
--trust-manifest-key names that key, or none for one that records none,
in a chain that shows no key and had no other HEAD fail: none vouches for
no chain whose data is found under a key. So a role without s3:GetObject on
a KMS dataset's data needs --trust-manifest-key with the dataset's key on
each prune that removes a version below a full version. A
key a manifest records by an alias, as sync --kms-key-id records one as
typed, is compared by the key the alias points at now, which prune asks of
kms:DescribeKey, once a run, only where it takes a manifest's record, as
above. That permission is optional: without it, the alias matches only itself, and
--trust-manifest-key naming the alias exactly as recorded, alias/<name> or
its alias ARN, vouches for the alias as the manifest records it, not for the key it points at today. A
HEAD of a kept version's data that fails otherwise is the run's error. A
dataset whose data isn't under a KMS key is pruned as before: only Object
Lock or bucket versioning tells a planted version there from a genuine one.

Before it changes anything, in a dry run too, prune checks that every object
the kept versions name, as each will be once compacted, is stored. When one
isn't, it changes nothing, exits 1, and names the version and the objects,
and whether they were missing already (a delete by hand, a lifecycle rule,
or a delete or balance that didn't finish or is still running) or are keys a
compaction would name that the versions don't read, or that one a prune
before v0.54.0 stored names. A dry run that can't list them warns on stderr
instead. Before it deletes anything, prune lists
the versions again, and deletes nothing and exits 1 when a kept version
builds on one it removes, through its manifest as stored then or through
such a backup. It also checks again that every object the kept versions name
is stored, and when one isn't (another command deleted it while prune ran)
deletes nothing, exits 1, and names the version and the objects. Each check
lists each upload the kept versions name objects in, one LIST request per
1,000 objects, and, for an upload with an object not found there, one more
under its legacy location, where a release before v0.44.0 given the prefix
with a trailing slash stored it. The first check doesn't list again the
uploads of the versions prune removes, which it listed for the plan; a dry
run lists those too.

A version's manifest names what prune deletes, and anyone who may write
under the prefix can store one that names any object of the bucket
(https://github.com/scttfrdmn/cargoship/issues/2662). So prune judges each
object it would delete that is outside the uploads/<id>/ of every version
it removes, that no other manifest here names, and that S3 stores (a HEAD
of it), at the key a manifest names or at another key prune deletes such an
object at, its pre-#1012 twin or its copy under the prefix with its //
collapsed, or, for a chunk in those roots, the key a release before #1637
read it at when that is outside them and the chunk isn't at its key
(https://github.com/scttfrdmn/cargoship/issues/2734). Before it changes
anything, in a dry run too, it refuses, exits 1, and names each one in no
upload's root. A direct upload before v0.31.0 stored each file at
<prefix>/<path>, and a balance --execute of a release from v0.42.0 to
v0.51.1 stored the chunks it made at the key such a release read them at,
under the prefix "uploads" or in a bucket named "uploads", which a planted
manifest places by the prefix and bucket it records
(https://github.com/scttfrdmn/cargoship/issues/2769): once you have checked
that the manifests are genuine, --allow-outside-objects deletes those in no
upload's root with the versions, and names each, in a dry run too. Any
other such object is another upload's, which prune never deletes, flag or
not, and refuses no prune over: it leaves it in place, names it as Not
deleted, in a dry run too, and prunes the rest. That is another upload's
manifest object, or one in the root of an upload whose manifest is stored
there, at any depth under the prefix, as another dataset's at
PREFIX/<sub>/uploads/<id>/ is, or one in any other upload root,
<base>/uploads/<id>/ in any spelling (q/uploads/, the pre-#1012 q//uploads/,
and /q/uploads/ and /q//uploads/, where a release before v0.44.0 stored the
dataset at s3://b//q) and at any depth: it may be the data of a dataset at
<base>, as a version a prune compacted still reads its ancestors' chunks in
their roots once their manifests are gone, and a balanced chunk's prior key
under a prefix that ends in /uploads is in a root of the dataset one level
up. The Not deleted line of such an object names its key and the root it is
in, and gives no command that deletes it: a version that names another
upload's objects may have been planted by anyone who may write under the
prefix, so check who wrote the versions that name one before you remove it
by hand. The prune still exits 0, and says so on stderr too, as a warning
that names the first such object (#2795). Any key with uploads/<segment>/ in it, whatever the segment, is in
such a root, so prune deletes no such object outside the prefix's own
uploads/ trees: a direct upload's file under a source directory named
uploads (<prefix>/web/uploads/logo/x.png), and, under the prefix "uploads",
whose keys are all in the bucket root's uploads/<x>/, a direct upload's
file in any directory and a balance's chunk at the key that release read it
at, so a genuine balance's chunks are listed there too. An object
another manifest names is kept, and the prune goes on. One in the root of an upload that holds no manifest, final or
partial, is a version's a prune removed, which a version that prune
compacted names, and is deleted; it asks that of each such root with a LIST
or two, and again just before it deletes, once it has compacted. Each object
is judged at every key prune would delete it at: one S3 stores at a key in
another upload root, as a balanced chunk's key a release before #1637 read
it at, under a prefix that ends in /uploads, is in a root of the dataset one
level up, is kept as one in that root.

Prune refuses too (exit 1, in a dry run too, and changes nothing) when an
object it would delete is in an upload root nested in the root of a version
it removes, uploads/<id>/ below its uploads/<id>/ (in any spelling: under
/PREFIX/, or under the prefix with its // or . or .. collapsed), or beside
one: under the prefix the upload there was stored under, where a direct
upload before v0.31.0 stored its files, unless that prefix is the version's
own root. The root and that prefix are matched with their // or . or ..
collapsed too, as a direct upload before v0.52.0 stored its files there.
Such a root is marked by what CargoShip writes in an upload's root: an
object directly in it whose name starts with "manifest." (a manifest,
gzipped, encrypted or partial, or a backup), a chunk under one of its
shard- directories, or a file under its files/, as a direct upload stores
before it saves its first manifest (unless the root is in the own files/
of a direct version it removes, and a version's manifest names the file).
Another upload may be stored there, as one whose prefix is inside
the version's root is, and a version planted or rewritten with PutObject
alone can name its objects; a release before v0.56.0 deleted them
(https://github.com/scttfrdmn/cargoship/issues/2935). The refusal names
each such root, the first 10, with the commands that check what it holds.
cargoship list reads only a final manifest, so a root it can't read may
still hold an upload that is still running, or was interrupted; aws s3 ls
--recursive lists the objects there and when each was written, but no
multipart upload that hasn't completed, which aws s3api
list-multipart-uploads lists. If anything is recent, wait before
--allow-nested-uploads, and check again. A version of
a tree that holds such a file itself, as a web
site's uploads/x/manifest.json, is refused too: the refusal names each such
file a pruned version's manifest names, and says how to tell who wrote it
(aws s3api head-object, or CloudTrail). --allow-nested-uploads prunes as
v0.55.0 did, and names each such root once it is done. The budget entries of
an upload stored there close with what was deleted only in a budget store
here that records them at that location; one in another store, such as
another machine's, stays open until budget reconcile runs with that store.
To tell, prune lists the roots of the versions it removes, one LIST per
1,000 of their objects, and just before it deletes, each such root an
object it deletes is in. A dry run that can't list them says so and goes
on; the prune refuses then, unless --allow-nested-uploads.

Prune also deletes the chunks a balance of a version it removes wrote under
that version's root (shard-N/chunk-rebalance-M) that no manifest names: those
there when it plans, which a dry run and the prompt count, and, listed again
once its deletes are done, those a balance stored while it ran, under each
version whose manifest that listing no longer shows, whatever happened to its
other deletes. Under a version whose manifest is still there, it names them
in a warning and leaves them: that manifest may name them, and a prune run
again deletes them with the version. Each listing is one LIST request per
1,000 objects of each version it removes.

An interrupted upload (one with a partial manifest only) that builds on a
version prune would remove, or names an object it would delete, stops the
prune, in a dry run too: resume it, or delete it, first. So does one whose
partial manifest can't be read; the refusal names the delete that removes it.

A dataset with a version whose manifest records a prefix with a leading
slash, as a release before v0.44.0 recorded one for s3://BUCKET//PREFIX and
create upload before v0.45.0 for --prefix /PREFIX, is refused, in a dry run
too, and nothing is deleted, when objects of that version are under
/PREFIX/uploads/<id>/ or the listing there fails
(https://github.com/scttfrdmn/cargoship/issues/2132). So is one whose PREFIX
has a // or a . or .. segment while objects are under that prefix with them
collapsed, where such a release stored a direct upload's files
(/X/Y/uploads/<id>/ for /X//Y, and /uploads/<id>/ for /X/..). To prune such
a dataset, move each such version's objects to the same keys under
PREFIX/uploads/<id>/, or delete the version with cargoship delete (dry run
first): newest first, once a full version builds on none of them, which the
next sync or upload --incremental of the dataset stores in place of a version
built on them (https://github.com/scttfrdmn/cargoship/issues/2594).

When a budget store exists, what S3 confirms it deleted closes the pruned
versions' entries in the accrual ledger, and those of the versions an earlier
prune deleted whose objects it deletes, booking the rest of a storage class's
minimum storage duration for data deleted before it ends. A version whose
objects a kept version still names stays open on what is left, by a listing
made after the prune. If that early deletion takes or keeps a cost budget
over its limit, prune warns; it doesn't refuse.

WARNING: deletion is IRREVERSIBLE. Use --dry-run to preview. A dataset that
holds any version with an encrypted manifest (--encrypt-manifest) isn't
supported, whatever --keep-last would keep; 'dataset versions' marks those
versions in its MANIFEST column. Nor is compacting a mixed chain: one
whose versions, from the kept version back to its full version, were partly
stored as direct uploads and partly packed into chunks
(https://github.com/scttfrdmn/cargoship/issues/1269). A full version's mode
follows the whole source tree's file count and size, unless upload's
--direct-upload, --force-direct-upload, --direct-upload=false or
--direct-upload-threshold-mb 0 chooses it. A flag that only shapes chunks
(--shard-count, --shard-strategy, a --compression-level other than 0,
--enable-dedup, --frame-size) packs a small tree into chunks too: in upload
since v0.51.0, and in a full version of sync or ghostship run since v0.52.0.
Since v0.52.0 an incremental of upload, sync or ghostship run keeps its
dataset's mode, so a dataset's mode changes only at a full version, except that
a file over 5 GiB, which no single object holds, packs an incremental of a
direct dataset into chunks, and upload's four flags above choose an
incremental's mode outright too. Such a prune is refused. A kept range that
starts at a full version compacts nothing, so it prunes whatever mode the older
versions were stored in. A plain upload starts a dataset of its own, so it is
no full version of an upload --incremental chain's dataset. sync --force of the
same directory to the same destination writes one, and since v0.54.0 so does
upload --incremental in place of a version built on a chain with a version held
rooted (https://github.com/scttfrdmn/cargoship/issues/2141).

A kept version whose chain's versions were uploaded from different source
directories (an upload --incremental --prev-manifest of a parent from another
directory) isn't compacted, so the prune is refused, in a dry run too: the
compacted manifest would merge both into one, with one root. Restore refuses
such a chain, and --allow-mixed-roots compacts it anyway; readers still name
the files outside the root it records, and restore refuses it without the
same flag.

A file that a pruned version holds and no kept version does leaves the backup
with the prune, which names each one, in a dry run too: a file a version
recorded deleted (sync --track-deletes), or one a full version left out. When
every kept version records that its sync doesn't track deletes, the dataset
promises that a file deleted from the source stays in the backup, so a prune
that drops a file no version recorded deleted is refused, in a dry run too;
--allow-dropping-files prunes it anyway. A version written before v0.52.0
records neither, so it only warns. Since v0.54.0 upload --incremental records
it too, for the full version it stores in place of a chain with a version held
rooted, and for a version built on one that records it, so such a dataset is
held to the same promise; one built on any other records neither, as before.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			if datasetID == "" {
				return fmt.Errorf("%w: --dataset-id is required (see 'cargoship dataset list')", ErrUsage)
			}
			if keepLast < 1 {
				return fmt.Errorf("%w: --keep-last must be >= 1", ErrUsage)
			}
			bucket, prefix, err := parseS3URL(args[0])
			if err != nil {
				return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1309
			}
			s3Client, kmsClient, err := datasetClients(ctx, region, bucket)
			if err != nil {
				return err
			}
			all, unreadable, sources, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
			if err != nil {
				return err
			}
			// #919: an unreadable manifest could be a member (or a kept version) of
			// this dataset, and pruning without it could delete objects it needs.
			if len(unreadable) > 0 {
				return pruneUnreadableError(unreadable)
			}
			fetch := inMemoryFetch(all)

			var members []*manifest.Manifest
			var encrypted []string
			for _, m := range all {
				id, derr := manifest.DatasetIDOf(ctx, m, fetch)
				if derr != nil {
					id = m.UploadID
				}
				if id != datasetID {
					continue
				}
				// #1937: the refusal counts them, and names the listing
				// that marks them. #2452: by what the read saw too.
				if manifestSealed(m, sources) {
					encrypted = append(encrypted, m.UploadID)
					continue
				}
				// #1023: the plan and the compaction resolve keys against the
				// prefix each manifest records. For a dataset copied or moved
				// here that is the original's prefix, so prune would delete the
				// original's objects and write a compacted manifest naming them.
				if strings.Trim(m.Prefix, "/") != strings.Trim(prefix, "/") {
					return fmt.Errorf("prune does not yet support a copied or moved dataset: version %s records prefix %q but was read from %q "+
						"(restore and verify read it from here; delete --allow-relocated removes it one upload at a time)", m.UploadID, m.Prefix, prefix)
				}
				members = append(members, m)
			}
			if len(encrypted) > 0 {
				// #2463: a version read sealed whose content says it isn't,
				// which CargoShip never writes, is refused as the writers
				// refuse it, before the encrypted-dataset refusal, whose
				// remedy ends by deleting the versions.
				if err := refuseForgedPruneVersion(datasetID, all, encrypted, sources); err != nil {
					return err
				}
				return encryptedPruneRefusal(bucket, prefix, datasetID, encrypted)
			}
			// #2139 review of 7f3f385a, M2: before the plan resolves their
			// keys, which it does as before #2132 for a version moved to the
			// current layout (manifest.HeldRooted).
			if err := refuseRootedPrune(ctx, s3Client, bucket, prefix, datasetID, members); err != nil {
				return err
			}

			// #1858 review round 3: and the versions that the backup of a
			// compaction that may still be undone builds on, read after the
			// manifests. Its undo chains the compacted version to them again.
			// #2802: read before the plan, which is made once, with them. A
			// plan made first without them returned its refusal, as of a
			// compaction of a version whose parent a backup pins, which the
			// plan with them doesn't make, and the pins were never read.
			newest, older := manifest.KeptByKeepLast(members, keepLast)
			pins, err := backupChains(ctx, s3Client, bucket, prefix, newest, byUploadID(all), sources, nil)
			if err != nil {
				return fmt.Errorf("unable to read the backups beside the kept versions, so nothing was changed: %w", err)
			}
			pinned := pinnedVersions(older, pins)
			ids := make([]string, len(pinned))
			for i, m := range pinned {
				ids[i] = m.UploadID
			}
			plan, err := manifest.PlanKeepLast(ctx, members, keepLast, fetch, ids...)
			if err != nil {
				return err
			}
			// #2154: and none of its compactions merges a version whose keys
			// name the bucket it was copied from, before it writes anything,
			// in a dry run too.
			if err := refuseQualifiedCompaction(ctx, plan.CompactIDs, fetch, bucket); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			// #1858 review round 4: on stderr, and prune exits 1 once it is
			// done, so a scheduled prune doesn't pass over a backup that
			// stops it pruning a version.
			printPins := func() {
				for _, m := range pinned {
					pin := pins[m.UploadID]
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  Keep: version %s too, which this prune would remove, so prune "+
						"exits 1: the backup %s, which a prune leaves beside the version it compacts until it has checked "+
						"the compaction, builds on it, so the compaction of version %s may still be undone onto it. %s\n",
						m.UploadID, pin.String(bucket), pin.of, interruptedCompactionAdvice(bucket, pin))
				}
			}
			// keptByBackup is the result of a prune that went as planned once
			// pinned were kept.
			keptByBackup := func() error {
				if len(pinned) > 0 {
					return ErrSilent
				}
				return nil
			}
			if len(plan.Prune) == 0 {
				printPins()
				also := ""
				if len(pinned) > 0 {
					also = fmt.Sprintf(", and %d that a compaction's backup builds on", len(pinned))
				}
				_, _ = fmt.Fprintf(out, "Nothing to prune: dataset %s has %d version(s); keeping last %d%s.\n",
					datasetID, len(plan.Keep), keepLast, also)
				return keptByBackup()
			}

			// #2614: and each kept version's chain is one a read trusts, as
			// sync judges the chain it builds on, before anything is said of
			// the plan or changed, in a dry run too. A version planted with
			// PutObject alone at the head, tombstoning files, was compacted,
			// stored again under the dataset's key, and their data deleted.
			// The #2697 review: the KMS keys the operator vouches for, which
			// a compaction stored as its manifest is may be stored under.
			// Round 3, 3: each --kms-key-id names, and storage.kms_key_id.
			trust := newPruneTrust(s3Client, kmsClient, bucket, prefix, trustPlaintext,
				newPruneKeys(s3Client, kmsClient, bucket, operatorKeys(kmsKeyIDs, userSettings().KMSKeyID)...))
			trust.trusted = trustKeys // #2752
			if err := trust.judgeKept(ctx, cmd.ErrOrStderr(), datasetID, plan.Keep, plan.CompactIDs, fetch,
				sources); err != nil {
				return err
			}
			// #2662: and every object it deletes is in a root a version it
			// removes stores its objects in, or is named by another manifest
			// here, which keeps it, in a dry run too, or --allow-outside-objects
			// takes it. A manifest planted over a pruned version had prune
			// delete any object of the bucket it named.
			outside, err := judgePrunedOutside(ctx, s3Client, bucket, prefix, datasetID, "nothing was changed", plan,
				all, allowOutside)
			if err != nil {
				return err
			}

			deletionKeys := outside.leave(prefix, pruneDeletionKeys(prefix, plan))
			// #2657: and it deletes no data under a KMS key that the chains
			// it keeps don't show, unless --trust-manifest-key names theirs.
			// A full version planted at the head, naming no data under a
			// KMS key, had prune delete the data of every version below it.
			// The #2657 review, round 1, finding 3: judged by the data it
			// deletes, deletionKeys, which only shrinks from here on.
			if err := trust.keyContinuity(ctx, cmd.ErrOrStderr(), datasetID, plan, sources, trustKeys, deletionKeys); err != nil {
				return err
			}
			priors := plan.PrunablePriorKeys()
			ownObjects := plan.PrunableOwnObjectKeys() // #2088 review, R2
			mergedFile := prunedMergedFile(plan)       // #2689 review round 4
			// #2126: and the copies of the pruned files a resume kept under
			// the prefix cleaned, of those it may list, in a dry run too.
			// The budget store's record counts every copy of the pruned
			// versions' files, those it keeps too, asked in the same roots.
			allCopies := plan.PrunableCleanedCopies()
			every := maps.Clone(allCopies)
			for _, m := range plan.Prune {
				maps.Copy(every, uploadCleanedCopies(m, prefix))
			}
			found, err := listableCopies(ctx, s3Client, bucket, prefix, every)
			if err != nil {
				return fmt.Errorf("unable to list the copies of the pruned versions' files under the prefix with its // or . "+
					"or .. collapsed, so nothing was changed: %w", err)
			}
			copies := map[string]bool{}
			for c, nested := range allCopies {
				if _, ok := found.listable[c]; ok {
					copies[c] = nested
				}
			}
			deletionKeys = slices.DeleteFunc(deletionKeys, func(k string) bool {
				_, c := allCopies[k]
				_, ok := copies[k]
				return c && !ok
			})

			_, _ = fmt.Fprintf(out, "Dataset %s: keep %d newest, prune %d older version(s).\n", datasetID, len(plan.Keep), len(plan.Prune))
			_, _ = fmt.Fprintf(out, "  Keep:  %s\n", versionLabels(plan.Keep))
			_, _ = fmt.Fprintf(out, "  Prune: %s\n", versionLabels(plan.Prune))
			printPins()
			for _, id := range plan.CompactIDs {
				_, _ = fmt.Fprintf(out, "  Compact: upload %s is rewritten self-contained (backup .pre-compact.bak) before its ancestors are removed.\n", id)
			}
			// #3005: and the kept versions it stores again with the time a
			// read by date counts them from, which it can do, in a dry run
			// too, before it writes anything.
			for _, id := range plan.StampIDs {
				_, _ = fmt.Fprintf(out, "  Stamp: upload %s is stored again recording that --as-of counts it from %s, the "+
					"time of the version it continues, which this prune removes.\n", id,
					plan.NotBefore[id].UTC().Format(time.RFC3339))
			}
			if err := checkPruneRewrites(ctx, s3Client, bucket, prefix, datasetID, plan, members, sources); err != nil {
				return err
			}
			// #1713 review: compaction bakes a chain's roots into one
			// manifest, where readers can't tell its versions apart.
			if err := mixedCompactions(ctx, out, plan, fetch, allowMixed); err != nil {
				return err
			}
			// #1757: and the files it drops from the backup.
			if err := droppedFiles(ctx, out, plan, fetch, allowDropping); err != nil {
				return err
			}
			// #1940 design, PR 5: and no version it removes or compacts
			// holds a file a balance before v0.52.0 moved that verify --deep
			// fails, in a dry run too: merging it, or removing its version,
			// deletes the chunk that holds its own bytes, which balance
			// --repair points it back at.
			misbalanced, err := refuseMisbalancedPrune(ctx, out, cmd.ErrOrStderr(), s3Client, bucket, prefix, plan,
				byUploadID(all), acceptUnresolved)
			if err != nil {
				return err
			}
			// #1637: an object a balance before #1637 wrote is at its prior
			// key, and is deleted there; it is one of the data objects.
			atPrior := ""
			if n := len(priors) - len(allCopies); n > 0 {
				atPrior = fmt.Sprintf(" (%d may be at an earlier release's key)", n)
			}
			_, _ = fmt.Fprintf(out, "  Delete: %d data object(s)%s + %d pruned manifest(s).\n", len(plan.PrunableObjectKeys()), atPrior, len(plan.Prune))
			outside.print(out, bucket, "")
			outside.warnKept(cmd.ErrOrStderr(), bucket, "") // #2795
			// #1981 review, F4: and the chunks a balance of a pruned version
			// wrote that no manifest names, as a balance that failed leaves
			// them, in a dry run too, so the plan, the prompt and what is
			// deleted agree.
			left, unlisted := unnamedBalanceChunks(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, plan.Prune, all, nil,
				deletionKeys)
			if len(left) > 0 {
				deletionKeys = append(deletionKeys, left...)
				_, _ = fmt.Fprintf(out, "  Also delete: %d chunk(s) under the pruned versions that a balance wrote and no "+
					"manifest names (a balance that failed left them, or one is still running).\n", len(left))
			}
			// #1714: and no interrupted upload builds on what it removes, in a
			// dry run too.
			if _, err := interruptedRefusal(ctx, s3Client, kmsClient, bucket, prefix, plan, all, deletionKeys); err != nil {
				return err
			}
			// #2126: and the copies of the pruned files that a resume kept
			// under the prefix cleaned, those stored, named in a dry run too.
			// Each it keeps is said once, here.
			// #2147 review, R1: naming each it would delete: not the copy of
			// a file a kept version reads (allCopies) or another manifest
			// names (keysNotNamedBy), nor a nested one, which it keeps.
			deniedTaken := map[string]bool{}
			for c, nested := range found.denied {
				if _, taken := allCopies[c]; taken {
					deniedTaken[c] = nested
				}
			}
			warnUnlistedCopies(cmd.ErrOrStderr(), bucket, prefix, found.deniedRoots,
				keysNotNamedBy(unnested(deniedTaken), all, plan.Prune, prefix), "the pruned versions'", "prune", "manifests")
			said, copiesStored, err := pruneCleanedCopies(ctx, out, s3Client, bucket, prefix, copies, priors, ownObjects)
			if err != nil {
				return err
			}
			unsaid := func(kept []string) []string {
				return slices.DeleteFunc(slices.Clone(kept), func(k string) bool { return said[k] })
			}
			// #2783, #2832: and what the root under the prefix cleaned of each
			// version it removes holds that it doesn't take, in a dry run too,
			// each object named once (prunedCleanedLeft). The record counts
			// it all where the version may have stored there.
			cleaned := withCleanedCopies(cleanedFilesOf(prefix, plan.Prune...), prefix, found, plan.Prune...)
			strays := listPrunedCleanedLeft(ctx, s3Client, bucket, prefix, plan, all, deletionKeys, cleaned)
			saidKept := slices.Collect(maps.Keys(said))
			for _, o := range outside.kept {
				saidKept = append(saidKept, o.keys...)
			}
			// #2935: and nothing it deletes is in, or beside, an upload root
			// nested in a root of a version it removes that holds what
			// CargoShip writes in an upload's root, in a dry run too, unless
			// --allow-nested-uploads: another upload may be stored there,
			// which a release before v0.56.0 deleted with them (#2877).
			nested, err := lookForPrunedNested(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, datasetID, plan,
				deletionKeys, allowNested, dryRun)
			if err != nil {
				return err
			}
			if err := nested.refusal("nothing was changed"); err != nil {
				return err
			}
			if allowNested {
				nested.touched.printTaken(out, bucket, "  ")
			}

			if dryRun {
				strays.print(out, bucket, prefix, saidKept)
				// #2438: and every object the kept versions would name once
				// compacted is stored, in a dry run too. One it can't list
				// is a warning here, as the pruned versions' roots are.
				if err := refuseUnstoredKeptObjects(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, datasetID, plan.Keep,
					plan.CompactIDs, all, nil); err != nil {
					return err
				}
				_, _ = fmt.Fprintln(out, "\n🔍 Dry run — nothing deleted.")
				return keptByBackup()
			}
			// #1454: confirm, delete and count the objects that exist, as
			// delete does (#1310). Most deletion keys are names a version may
			// have used (each manifest's other forms, the pre-#1012
			// locations), so counting them reported 10 objects deleted for a
			// version that held 2. #2147 review, nit: the copies were
			// listed for what it says of them, so their root isn't again.
			rest := slices.DeleteFunc(slices.Clone(deletionKeys), func(k string) bool {
				_, c := copies[k]
				return c
			})
			present, listed, err := existingObjects(ctx, s3Client, bucket, prefix, rest, priors)
			if err != nil {
				return fmt.Errorf("unable to list the objects of the pruned versions, so nothing was changed: %w", err)
			}
			// #2438: and every object the kept versions would name once
			// compacted is stored, before anything is written, so a version
			// isn't compacted to name objects that aren't, and the check
			// before the deletes blames another command only for what was
			// deleted since. The pruned versions' roots, which a compaction
			// names objects in, were just listed.
			if err := refuseUnstoredKeptObjects(ctx, nil, s3Client, bucket, prefix, datasetID, plan.Keep, plan.CompactIDs,
				all, listingOf(prefix, rest, listed)); err != nil {
				return err
			}
			maps.Copy(present, copiesStored)
			// #1637: an object at an earlier release's key is deleted only
			// when it can't be another upload's.
			deletionKeys, keptPriors, err := deletablePriors(ctx, manifest.NewStoredUploads(s3Client, bucket), present.only(deletionKeys), priors, ownObjects, present)
			if err != nil {
				return fmt.Errorf("unable to check the objects of the pruned versions, so nothing was changed: %w", err)
			}
			printCleanedCopies(out, bucket, copies, nil, printKeptMergedFiles(out, bucket, prefix, unsaid(keptPriors), mergedFile),
				"them", "its version's")
			strays.leaving(deletionKeys).print(out, bucket, prefix, saidKept, keptPriors)
			if !force {
				_, _ = fmt.Fprintf(out, "\n⚠️  This permanently deletes %d objects. Type 'yes' to confirm: ", len(deletionKeys))
				reader := bufio.NewReader(os.Stdin)
				resp, rerr := reader.ReadString('\n')
				if rerr != nil {
					return fmt.Errorf("failed to read confirmation: %w", rerr)
				}
				if strings.TrimSpace(strings.ToLower(resp)) != "yes" {
					_, _ = fmt.Fprintln(out, "❌ Prune cancelled")
					return ErrSilent // #1464: nothing pruned, so not exit 0
				}
			}

			// 1. Concurrency guard, BEFORE anything is rewritten (#1022): a
			//    version that landed while the operator read the prompt stops
			//    the prune with nothing changed. Compacting first and then
			//    aborting left rewritten manifests that name their former
			//    ancestors' objects by key, which the delete guard couldn't see.
			if _, _, err := relistUnchanged(ctx, s3Client, kmsClient, bucket, prefix, datasetID, all, "rewriting anything"); err != nil {
				return err
			}
			if _, err := interruptedRefusal(ctx, s3Client, kmsClient, bucket, prefix, plan, all, deletionKeys); err != nil {
				return fmt.Errorf("%w; aborting before rewriting anything", err)
			}
			// 2. Compact every kept version whose parent is pruned (verified) so
			//    a mid-run failure never strands a kept version. A forked dataset
			//    has one per branch (#1019).
			own := map[string]bool{}
			var stored []string // compacted on this run, in order
			var done []string   // compacted or stamped on this run, in order (#3005)
			for _, id := range plan.CompactIDs {
				compacted, err := compactVersion(ctx, cmd.ErrOrStderr(), s3Client, bucket, prefix, id, datasetID,
					plan.NotBefore[id], misbalanced.members, sources, trust)
				if err != nil {
					return compactionFailed(bucket, prefix, id, stored, err)
				}
				if !compacted {
					_, _ = fmt.Fprintf(out, "✅ Upload %s is self-contained already (another prune compacted it meanwhile).\n", id)
					// The #3035 review, 4: it counts from the time this prune's
					// compaction would record, too. The other prune's may record
					// an earlier one: a release before v0.57.0 records none, and
					// a prune that planned against other versions records
					// theirs. So it is stamped as a kept version this prune
					// doesn't compact is, as it is read now: the listing read
					// it before the other prune stored its compaction.
					stamped, err := stampVersion(ctx, "prune", cmd.ErrOrStderr(), s3Client, bucket, prefix, id,
						plan.NotBefore[id], nil)
					if err != nil {
						return stampRefusal(datasetID, id, plan, members, "stopped pruning", "and nothing is deleted", done, err)
					}
					if stamped {
						done = append(done, id)
						_, _ = fmt.Fprintf(out, "✅ Stored upload %s again, recording that --as-of counts it from %s.\n", id,
							plan.NotBefore[id].UTC().Format(time.RFC3339))
					}
					continue
				}
				own[id] = true
				stored = append(stored, id)
				done = append(done, id)
				_, _ = fmt.Fprintf(out, "✅ Compacted upload %s (self-contained).\n", id)
			}
			// 2b. #3005: store again each kept version it doesn't compact whose
			//     version it continues the prune removes, recording the time a
			//     read by date counted it from, before anything is deleted.
			//     After the compactions, which check that the versions they
			//     merge are as listed: a version kept for a backup is one of
			//     them. A stamp that fails stops the prune before any delete.
			for _, id := range plan.StampIDs {
				stamped, err := stampVersion(ctx, "prune", cmd.ErrOrStderr(), s3Client, bucket, prefix, id,
					plan.NotBefore[id], sources)
				if err != nil {
					return stampRefusal(datasetID, id, plan, members, "stopped pruning", "and nothing is deleted", done, err)
				}
				done = append(done, id)
				if !stamped {
					_, _ = fmt.Fprintf(out, "✅ Upload %s records the time --as-of counts it from already (another prune "+
						"stored it meanwhile).\n", id)
					continue
				}
				_, _ = fmt.Fprintf(out, "✅ Stored upload %s again, recording that --as-of counts it from %s.\n", id,
					plan.NotBefore[id].UTC().Format(time.RFC3339))
			}
			// 3. Check again: compaction takes time. Aborting here leaves the
			//    compacted versions, which are valid and keep their dataset.
			after, afterSources, err := relistUnchanged(ctx, s3Client, kmsClient, bucket, prefix, datasetID, all, "any delete")
			if err != nil {
				return err
			}
			partials, err := interruptedRefusal(ctx, s3Client, kmsClient, bucket, prefix, plan, after, deletionKeys)
			if err != nil {
				return fmt.Errorf("%w; aborting before any delete (the compacted versions are valid)", err)
			}
			//    #1858 review round 3: and no kept version builds on a version
			//    it removes, now or once a compaction another prune may still
			//    undo is undone. The listing is compared by which versions it
			//    holds only.
			if err := keptChainsRefusal(ctx, s3Client, bucket, prefix, plan, after, afterSources, own); err != nil {
				return err
			}
			//    #1858 review round 2: and every object a kept version names is
			//    stored. A balance during a compaction, with a second prune
			//    trusting it, lost every file of the kept version.
			if err := refuseMissingKeptObjects(ctx, s3Client, bucket, prefix, plan.Keep, after); err != nil {
				return err
			}
			//    Nothing closes the window from these checks to the deletes
			//    below: an upload that starts on a pruned version, or saves its
			//    first partial manifest, in it isn't seen. It is the same window
			//    relistUnchanged leaves for a new final version. #3139: a
			//    version or an interrupted upload stored in it that needs what
			//    the deletes may have removed is named after them
			//    (removal.checked); the fence that keeps it out is #3112's.
			// 4. Delete the pruned objects that no kept version references and
			//    no other manifest here names (#1022): a version compacted by an
			//    earlier aborted prune, or a legacy dataset that one split in two.
			deletionKeys = keysNotNamedBy(deletionKeys, after, plan.Prune, prefix)
			//    #2662: and no upload has stored its manifest meanwhile in a
			//    root the plan took for a pruned ancestor's, asked again.
			again, err := judgePrunedOutside(ctx, s3Client, bucket, prefix, datasetID,
				"nothing was deleted (the compacted versions are valid)", plan, after, allowOutside)
			if err != nil {
				return err
			}
			again.kept = slices.DeleteFunc(again.kept, func(o prunedObject) bool {
				return slices.ContainsFunc(outside.kept, func(k prunedObject) bool { return k.key == o.key })
			})
			again.print(out, bucket, " (an upload's manifest was stored in their root since the plan)")
			again.warnKept(cmd.ErrOrStderr(), bucket, " (an upload's manifest was stored in their root since the plan)")
			deletionKeys = again.leave(prefix, deletionKeys)
			//    #1637: and no upload stored at an earlier release's key
			//    meanwhile.
			deletionKeys, keptNow, err := deletablePriors(ctx, manifest.NewStoredUploads(s3Client, bucket), deletionKeys, priors, ownObjects, present)
			if err != nil {
				return fmt.Errorf("unable to re-check the objects of the pruned versions, so nothing was deleted: %w", err)
			}
			printCleanedCopies(out, bucket, copies, nil, printKeptMergedFiles(out, bucket, prefix, unsaid(keptNow), mergedFile),
				"them", "its version's")
			//    #2935: and nothing stored its first manifest or chunk
			//    meanwhile in a nested root what it deletes is in.
			if err := nested.lookAgain(ctx, cmd.ErrOrStderr(), s3Client, deletionKeys); err != nil {
				return err
			}
			if err := nested.refusal("nothing was deleted (the compacted versions are valid)"); err != nil {
				return fmt.Errorf("%w (found re-checking just before the deletes)", err)
			}
			// #1473: what S3 confirms deleted closes the pruned versions'
			// accrual entries, from listings of their roots made just before
			// and after the deletion. A version some of whose data a kept
			// one names keeps its entry open on what is left. So do the
			// versions an earlier prune deleted, whose objects a pruned
			// version's compacted manifest names (#1941 review, F2).
			pruned := make([]uploadAt, 0, len(plan.Prune))
			for _, m := range plan.Prune {
				pruned = append(pruned, uploadAt{prefix: prefix, id: m.UploadID})
			}
			// #2110: and the files a direct upload before #2052 stored under
			// the prefix cleaned, which it deletes there (#2088). #2126: and
			// the copies of their files a resume kept there, those it leaves
			// in a root S3 denies it listing too (#2147 review, M1).
			// #2783, #2832: and the root there of each version that may have
			// stored there, whole (prunedCleanedLeft.bound).
			rec := listBeforeDeletion(ctx, cmd.ErrOrStderr(), s3Client, bucket, cost.ClosePrune, pruned, deletionKeys,
				strays.bound(cleaned, prefix))
			removed := pruneRemoval(s3Client, kmsClient, bucket, prefix, datasetID, after, afterSources, partials) // #3139
			deleted, confirmed, err := deleteS3ObjectsConfirmed(ctx, removed.sent, bucket, deletionKeys)
			// #2015: and when a delete failed, or its answer didn't confirm
			// it, it doesn't say the versions are pruned.
			printPruneOutcome(out, len(plan.Prune), deleted, len(deletionKeys), err)
			// #1865: and the chunks a balance of a pruned version stored
			// under its root while prune ran. Prune deleted the version's
			// manifest, the only one that names them, and left them, billed.
			// #1981 review, F3: listed once the deletes are done, so a
			// balance's last chunk that lands after any earlier listing, with
			// its manifest before the deletes, is in it. A balance whose
			// manifest lands after them finds the manifest gone, and deletes
			// its own new chunks. #1981 review round 3, N1: each root whose
			// manifest is gone is swept, whatever happened to the other keys.
			// The sweep ran only when every delete succeeded, so one key S3
			// refused, as Object Lock does, left a balance's chunks named by
			// nothing, and no later prune or delete finds them. Round 4, L1:
			// whether the manifest is gone is what that listing shows, not
			// what S3 answered.
			confirmed = append(confirmed, sweepPrunedRoots(ctx, out, cmd.ErrOrStderr(), s3Client, bucket, prefix,
				plan.Prune, after, deletionKeys, unlisted)...)
			// What S3 confirmed deleted is recorded however the prune ends:
			// a failed delete, or a version a backup keeps, undoes none of it.
			rec.record(ctx, out, cmd.ErrOrStderr(), confirmed)
			if allowNested {
				nested.touched.printDeleted(out, bucket, "  ") // #2935
			}
			// #3139: and, however the deletes ended, a listing made now names
			// each version or interrupted upload new or changed since the
			// checks above that needs what they may have removed: one that
			// builds on a version they removed, as `upload --incremental` of
			// one or a fork does, or a kept one stored again meanwhile.
			if failed := removed.checked(ctx, confirmed, err); failed != nil {
				return failed
			}
			return keptByBackup()
		},
	}
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "Dataset ID to prune (from 'cargoship dataset list')")
	cmd.Flags().IntVar(&keepLast, "keep-last", 0, "Keep the newest N versions; delete older ones (required, >= 1)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview what would be pruned without deleting")
	cmd.Flags().BoolVar(&force, "force", false, "Skip the confirmation prompt")
	cmd.Flags().BoolVar(&allowDropping, "allow-dropping-files", false,
		"Prune a dataset whose kept versions don't track deletes even though files that only the pruned versions hold "+
			"leave the backup")
	cmd.Flags().BoolVar(&allowMixed, "allow-mixed-roots", false,
		"Compact a kept version whose chain's versions were uploaded from different source directories into one manifest "+
			"(restore then refuses it, and readers warn, without the same flag)")
	addTrustPlaintextManifestFlag(cmd, &trustPlaintext) // #2614
	cmd.Flags().StringSliceVar(&kmsKeyIDs, "kms-key-id", nil,
		"A KMS key (ID, ARN or alias) the dataset's writers store it under, as sync's --kms-key-id names it; "+
			"repeatable, or comma-separated, and added to the config file's storage.kms_key_id. Prune stores a "+
			"compaction as before. Where none of the data it names is under a KMS key, it stores it under the key its "+
			"manifest is stored under only when that is one of these keys or the bucket's default encryption's, and "+
			"refuses otherwise, as it refuses the backup of a manifest under a key none of the data is under (#2697). "+
			"Where its chain's base doesn't show the key of the data it is judged by, it stores it under that key only "+
			"when that is one of these keys, the bucket's default encryption's or one --trust-manifest-key names, and "+
			"refuses otherwise (#2752). After a change of key, name the new key here once, or set storage.kms_key_id "+
			"to it")
	cmd.Flags().Var(&trustKeys, "trust-manifest-key",
		"Prune though the versions it keeps show their data under this KMS key (a key ARN or key ID, or an alias, "+
			"alias/<name> or its alias ARN, exactly as a manifest records it, which vouches for the alias as recorded, "+
			"not for the key it points at today; repeatable, or a comma list), or with none under no KMS key, while data it deletes is under another, as "+
			"after a key rotation or a move out of KMS, or record it so where S3 refuses a HEAD of their data; without "+
			"it such a prune is refused, as a version planted at "+
			"the head may have taken the dataset's place (#2657). A key it names also lets a compaction be stored under "+
			"it where its chain's base doesn't show it, as after sync --kms-key-id named a new key without --force "+
			"(#2752). It vouches for this run alone, and stores nothing differently")
	cmd.Flags().BoolVar(&allowOutside, "allow-outside-objects", false,
		"Also delete the objects the pruned versions' manifests name outside their own uploads/<id>/, at their keys "+
			"or at the keys a release before #1637 read their chunks at, which prune "+
			"otherwise refuses: the files of a direct upload before v0.31.0, at PREFIX/<path>, and the chunks a balance "+
			"--execute from v0.42.0 to v0.51.1 made in a bucket named \"uploads\". Check the manifests are "+
			"genuine first: a planted one can name any object of the bucket. Never deletes one in any upload's root, "+
			"<base>/uploads/<id>/ in any spelling and at any depth, nor an upload's manifest: those are left in place "+
			"and listed as Not deleted, with their roots, with or without it, and refuse no prune, as is any whose key "+
			"has uploads/<segment>/ in it: a direct upload's file under a source directory named uploads, and under "+
			"the prefix \"uploads\" a balance's chunk. Each may be another dataset's: check who wrote the versions "+
			"that name one before you remove it by hand")
	cmd.Flags().BoolVar(&allowNested, allowNestedUploadsFlag, false, allowNestedUploadsUsage("the versions", false)) // #2935
	cmd.Flags().BoolVar(&acceptUnresolved, "accept-unresolved", false,
		"Prune though a version it removes or compacts holds files a balance before v0.52.0 moved whose order can't be "+
			"told (ORDER UNKNOWN), accepting them as they are: a compaction that merges them records them as unresolved, "+
			"and verify --deep keeps reporting them. It accepts MISBALANCED and UNRESOLVED files only in a copy, which "+
			"balance --repair refuses; balance --repair repairs or accepts them in any other version")
	return cmd
}

// printPruneOutcome says on out how prune's deletes ended: the count of
// versions pruned and of objects deleted, or, when the delete failed (err),
// how many of the planned objects it deleted, and not that the versions are
// pruned (#2015).
func printPruneOutcome(out io.Writer, versions, deleted, planned int, err error) {
	if err != nil {
		_, _ = fmt.Fprintf(out, "⚠️  Prune incomplete: deleted %d of %d object(s); the error names the rest.\n",
			deleted, planned)
		return
	}
	_, _ = fmt.Fprintf(out, "✅ Pruned %d version(s); deleted %d object(s).\n", versions, deleted)
}

// prunedManifestKeys returns the manifest object keys of the pruned versions,
// minus any key a kept version's effective view references (#1021). Before
// #1020 a direct upload stored a root-level source file at
// uploads/<id>/<relpath>, so a file named manifest.json sat at the pruned
// version's uncompressed-manifest key; a kept version that never changed it
// still reads it from there, and deleting it made that version unrestorable.
// pruneDeletionKeys is every object a prune of plan deletes: the pruned versions'
// data objects that no kept version needs, then their manifest objects.
//
// #1117: a version a pre-#1012 sync stored under "<prefix>//uploads/…" has its
// chunks there (restore reads them there, #1113), so each data key's legacy
// slashed form is deleted too; deleting one that doesn't exist is a no-op. A twin
// a kept version names is left alone, and so is the twin of a key outside every
// upload's root, where no release stored one (prunedLegacyTwin, #2732 review).
//
// #1637: so is the PriorObjectKey of each chunk a balance before #1637 may have
// stored there (plan.PrunablePriorKeys). The prune deletes one only when it
// can't be another upload's (deletablePriors).
func pruneDeletionKeys(prefix string, plan *manifest.PrunePlan) []string {
	data := plan.PrunableObjectKeys()
	keys := append([]string{}, data...)
	seen := make(map[string]bool, len(data))
	for _, k := range data {
		seen[k] = true
	}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range data {
		if legacy, ok := prunedLegacyTwin(prefix, plan, k); ok {
			add(legacy)
		}
	}
	for _, prior := range slices.Sorted(maps.Keys(plan.PrunablePriorKeys())) {
		add(prior)
	}
	return append(keys, prunedManifestKeys(prefix, plan)...)
}

// prunedMergedFile reports whether a key of plan's pruned versions is a file
// of an upload a prune before v0.52.0 merged into one of them, which the
// prune keeps (manifest.ObjectKeys.CompactedRootFile, #2689), so as to say
// it apart (printKeptMergedFiles, #2689 review round 4).
func prunedMergedFile(plan *manifest.PrunePlan) func(string) bool {
	keys := make([]*manifest.ObjectKeys, 0, len(plan.Prune))
	for _, m := range plan.Prune {
		keys = append(keys, manifest.NewObjectKeys(m, m.Prefix))
	}
	return func(k string) bool {
		return slices.ContainsFunc(keys, func(at *manifest.ObjectKeys) bool { return at.CompactedRootFile(k) })
	}
}

// pruneCleanedCopies says which of copies, the copies of the pruned versions'
// files that a resume kept where a direct upload before #2052 stored them
// (manifest.PrunePlan.PrunableCleanedCopies, #2126), are stored, and of those
// which the prune deletes and which it keeps, and why (deletablePriors, with
// priors and own as the plan gives them). It returns those it keeps, which
// it has said, and those stored, with their sizes, which the prune counts
// as its existingObjects would: #2147 review, nit, it listed their root
// again. A copy is one of the plan's deletion keys, as a prior key, so what
// it says is what the prune does: the checks before the deletes may keep
// more, and say them.
func pruneCleanedCopies(ctx context.Context, out io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string,
	copies map[string]bool, priors map[string][]string, own map[string]bool) (said map[string]bool, stored existingSet, err error) {
	if len(copies) == 0 {
		return nil, nil, nil
	}
	keys := slices.Sorted(maps.Keys(copies))
	found, _, err := existingObjects(ctx, client, bucket, prefix, keys, priors)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to list the copies of the pruned versions' files under the prefix with its // or . or .. "+
			"collapsed, so nothing was changed: %w", err)
	}
	deleting, kept, err := deletablePriors(ctx, manifest.NewStoredUploads(client, bucket), found.only(keys), priors, own, found)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to check the copies of the pruned versions' files, so nothing was changed: %w", err)
	}
	printCleanedCopies(out, bucket, copies, deleting, kept, "them", "its version's")
	said = make(map[string]bool, len(kept))
	for _, k := range kept {
		said[k] = true
	}
	return said, found, nil
}

// unnamedBalanceChunks returns, sorted, the chunks a balance wrote
// (parseBalanceChunkName) under the roots of pruned, the versions a prune
// removes, that keys, what it deletes, leave out and no manifest of
// manifests but except's names (#1865, #1981 review F4). Before the prune
// deletes anything, except is nil: a chunk a pruned version's manifest names
// is one the prune deletes, or one a kept version needs through it, and one
// no manifest names was left by a balance that failed, or is a running
// one's. Once the deletes are done, except is pruned, whose manifests are
// gone: a balance of one of them stored those while the prune ran. Nothing
// else under those roots is one: a user's file, or a dataset whose prefix is
// below one. A listing that fails is a warning on errOut: those chunks, if
// any, are left in place, billed. unlisted holds the IDs of the versions
// whose roots couldn't be listed.
func unnamedBalanceChunks(ctx context.Context, errOut io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string,
	pruned, manifests, except []*manifest.Manifest, keys []string) (more []string, unlisted map[string]bool) {
	planned := make(map[string]bool, len(keys))
	for _, k := range keys {
		planned[k] = true
	}
	unlisted = map[string]bool{}
	for _, m := range pruned {
		roots := uploadRoots(prefix, m.UploadID)
		listed, err := listObjectsUnder(ctx, client, bucket, roots)
		if err != nil {
			warnUnlistedPrunedRoot(errOut, m.UploadID, err)
			unlisted[m.UploadID] = true
			continue
		}
		more = append(more, balanceChunksListed(listed, roots, planned)...)
	}
	more = keysNotNamedBy(more, manifests, except, prefix)
	sort.Strings(more)
	return more, unlisted
}

// warnUnlistedPrunedRoot warns on errOut that the roots of pruned version id
// couldn't be listed, so the chunks a balance of it wrote that no manifest
// names, if any, are left in place.
func warnUnlistedPrunedRoot(errOut io.Writer, id string, err error) {
	_, _ = fmt.Fprintf(errOut, "Warning: couldn't list the objects of pruned version %s, so the chunks a balance "+
		"of it wrote that no manifest names, if any, are left in place: %v\n", id, err)
}

// balanceChunksListed returns the objects of listed, a listing of roots, an
// upload's, that a balance wrote (parseBalanceChunkName) and that planned
// doesn't hold.
func balanceChunksListed(listed map[string]listedObject, roots []string, planned map[string]bool) []string {
	var more []string
	for k := range listed {
		if planned[k] {
			continue
		}
		for _, root := range roots {
			if rel, under := strings.CutPrefix(k, root); under {
				if _, _, ok := parseBalanceChunkName(rel); ok {
					more = append(more, k)
				}
				break
			}
		}
	}
	return more
}

// sweepPrunedRoots deletes, once a prune's deletes, keys, are done, the
// chunks a balance of a pruned version stored while the prune ran (#1865):
// under the roots of each of pruned, the versions it removes, those a
// balance wrote (parseBalanceChunkName) that keys leave out and that no
// manifest of kept but pruned's names. Each root is listed once, and swept
// only when that listing shows none of its version's manifest keys
// (ManifestObjectKeys): a manifest still there may be the balance's, which
// names them, so they are left with it, with a warning on errOut, and a
// prune run again once it can be deleted deletes them with the version
// (#1981 review round 3, N1). S3's answer to the deletes doesn't show a
// manifest gone: a quiet DeleteObjects lists only the keys it couldn't
// delete, so a key in neither list reads as deleted (round 4, L1). It says
// on out how many it deleted, warns on errOut of each it couldn't, and
// returns those S3 confirmed deleted.
//
// #2035 review, M2 (c): under the root of a version in unlisted, whose
// listing before the plan failed, such a chunk may be one a failed balance
// left before the plan, which the plan couldn't count; it is said to be one
// or the other, not one stored while the prune ran.
func sweepPrunedRoots(ctx context.Context, out, errOut io.Writer, client *s3.Client, bucket, prefix string,
	pruned, kept []*manifest.Manifest, keys []string, unlisted map[string]bool) []string {
	planned := make(map[string]bool, len(keys))
	for _, k := range keys {
		planned[k] = true
	}
	var more []string
	unplanned := map[string]bool{}
	for _, m := range pruned {
		roots := uploadRoots(prefix, m.UploadID)
		listed, err := listObjectsUnder(ctx, client, bucket, roots)
		if err != nil {
			warnUnlistedPrunedRoot(errOut, m.UploadID, err)
			continue
		}
		left := keysNotNamedBy(balanceChunksListed(listed, roots, planned), kept, pruned, prefix)
		if len(left) == 0 {
			continue
		}
		sort.Strings(left)
		if slices.ContainsFunc(manifest.ManifestObjectKeys(prefix, m.UploadID), func(k string) bool {
			_, ok := listed[k]
			return ok
		}) {
			urls := make([]string, len(left))
			for i, k := range left {
				urls[i] = "s3://" + bucket + "/" + termsafe.LineFor(errOut, k) // #2879: a row each
			}
			_, _ = fmt.Fprintf(errOut, "Warning: the manifest of pruned version %s is still stored once this prune's "+
				"deletes are done, so the %d chunk(s) a balance of it stored while this prune ran are left with it, "+
				"which it may name; run prune again once it can be deleted:\n  %s\n", m.UploadID, len(left),
				strings.Join(urls, "\n  "))
			continue
		}
		if unlisted[m.UploadID] {
			for _, k := range left {
				unplanned[k] = true
			}
		}
		more = append(more, left...)
	}
	if len(more) == 0 {
		return nil
	}
	_, confirmed, err := deleteS3ObjectsConfirmed(ctx, client, bucket, more)
	done := make(map[string]bool, len(confirmed))
	for _, k := range confirmed {
		done[k] = true
	}
	var meanwhile, before, left int
	for _, k := range more {
		switch {
		case !done[k]:
			left++
		case unplanned[k]:
			before++
		default:
			meanwhile++
		}
	}
	if len(unplanned) < len(more) {
		_, _ = fmt.Fprintf(out, "  Also deleted %d chunk(s) that a balance of a pruned version stored while this prune ran.\n",
			meanwhile)
	}
	if len(unplanned) > 0 {
		_, _ = fmt.Fprintf(out, "  Also deleted %d chunk(s) under the pruned versions that a balance wrote and no manifest "+
			"names, which the listing before the plan couldn't count (a balance that failed left them, or one stored "+
			"them while this prune ran).\n", before)
	}
	if err != nil {
		var urls []string
		for _, k := range more {
			if !done[k] {
				urls = append(urls, "s3://"+bucket+"/"+k)
			}
		}
		_, _ = fmt.Fprintf(errOut, "Warning: couldn't delete %d of those chunk(s); nothing names them, so they are left "+
			"in place, billed, and can be deleted: %v\n  %s\n", left, err, strings.Join(urls, "\n  "))
	}
	return confirmed
}

func prunedManifestKeys(prefix string, plan *manifest.PrunePlan) []string {
	var keys []string
	for _, m := range plan.Prune {
		// #1012: every key the manifest may have, at the normalized location and
		// the legacy one. "<prefix>/uploads/…" built by hand named only the legacy
		// "/uploads/…" at a bucket root, so prune deleted a pruned version's data
		// and left its manifest.
		//
		// #2004: its partial manifests first. A resume that couldn't delete its
		// partial (a ghostship cycle's, whose role can't) left it beside the
		// final one, and a prune that left it made the version's root hold only
		// a partial manifest, which every reader takes for an interrupted
		// upload. Before the final manifest, as the data is.
		for _, key := range append(manifest.PartialManifestObjectKeys(prefix, m.UploadID),
			manifest.ManifestObjectKeys(prefix, m.UploadID)...) {
			// A legacy key is skipped too when its normalized form is kept. S3
			// keeps "p//uploads/x" and "p/uploads/x" apart, but stores that map
			// keys onto a filesystem (MinIO in FS mode; the Substrate emulator
			// before v0.136.0, #2142) don't,
			// and there deleting the legacy twin deletes the kept file.
			if plan.KeepObjectKeys[key] || plan.KeepObjectKeys[normalizedObjectKey(key)] {
				continue
			}
			keys = append(keys, key)
		}
	}
	return keys
}

// droppedFiles names the files a prune of plan drops from the backup: those
// a pruned version holds and no kept version does (#1757), the first
// manifest.MaxNamedSkipped of them. When every kept version records that its
// sync doesn't track deletes, the dataset promises to keep a file deleted
// from the source, so a prune that drops one no version recorded deleted is
// refused unless allow. A full version left those files out: sync --force; a
// sync or ghostship cycle in place of a chain of two source roots, or of a
// version compacted from one (#1870), or of a chain with legacy chunks
// (#1642); a sync, ghostship cycle or upload --incremental in place of a
// chain with a version held rooted (#2141); a ghostship cycle on a version that records a relative root
// (#1782, #1803); or a ghostship cycle whose cached version was deleted, or
// whose expired manifest cache entry couldn't be re-validated (before
// v0.52.0, every expiry, every 30 days). Or the dataset forked with no full
// version (#1019): two agents under one writer id, or two syncs that
// overlapped, each built a version on one, and the prune keeps one fork
// (#1826 review round 2). Or a path changed between a directory and a file
// in the source, and a kept version's file stands where the dropped file
// can't be beside it (#2195); the refusal names that cause for those
// (unrecordedDropsError, #2299). A file a version recorded deleted while the
// syncs tracked deletes isn't refused (#1757 review).
func droppedFiles(ctx context.Context, out io.Writer, plan *manifest.PrunePlan, fetch manifest.ChainFetcher, allow bool) error {
	dropped, err := plan.DroppedPaths(ctx, fetch)
	if err != nil {
		return err
	}
	if len(dropped) == 0 {
		return nil
	}
	if plan.KeepsDeletedFiles() && !allow {
		if kept := plan.UnrecordedDrops(dropped); len(kept) > 0 {
			return unrecordedDropsError(kept, plan.TypeChanges(kept))
		}
	}
	_, _ = fmt.Fprintf(out, "  ⚠️  Drop: %d file(s) no kept version holds leave the backup with the pruned versions: %s.\n",
		len(dropped), printableList(dropped))
	return nil
}

// printableList is namedList of paths, each made printable (printable,
// #2299 review): a manifest's paths are whatever its writer recorded, and
// a fleet writer's credentials can record one that holds a terminal escape
// or a newline.
func printableList(paths []string) string {
	named := make([]string, 0, min(len(paths), manifest.MaxNamedSkipped))
	for _, p := range paths[:cap(named)] {
		named = append(named, printable(p))
	}
	return namedListOf(named, len(paths))
}

// unrecordedDropsError is droppedFiles' refusal of a prune that drops kept,
// files no kept version holds and no version recorded deleted. changed are
// those of them whose path changed between a directory and a file in the
// source (manifest.TypeChanges): the refusal names that cause, and the kept
// file at each one's place, and names the causes of a full version or a fork
// only for the others (#2299). It named only those, so a refusal after a type
// change (#2195) sent the user to look for a sync --force or a fork.
func unrecordedDropsError(kept []string, changed []manifest.TypeChange) error {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "refusing to prune: the kept versions record that this dataset's syncs don't track deletes "+
		"(sync, or ghostship run, without --track-deletes, and since v0.54.0 upload --incremental on such a version, "+
		"or one that stores a full version of the dataset), so a file deleted from the source stays in the "+
		"backup. This prune would remove the last versions that hold %d file(s) that no kept version does and "+
		"no version recorded deleted: %s. ", len(kept), printableList(kept))
	if len(changed) > 0 {
		subject, them := "They", "them"
		switch {
		case len(changed) == len(kept) && len(kept) == 1:
			subject, them = "It", "it"
		case len(changed) < len(kept):
			subject = fmt.Sprintf("%d of them", len(changed))
			if len(changed) == 1 {
				them = "it"
			}
		}
		// #2299 review: both by their place under the root, made printable.
		named := make([]string, 0, min(len(changed), manifest.MaxNamedSkipped))
		for _, c := range changed[:cap(named)] {
			if c.Under {
				named = append(named, fmt.Sprintf("%s (under %s, a file in a kept version)", printable(c.At), printable(c.File)))
			} else {
				named = append(named, fmt.Sprintf("%s (a directory holding %s in a kept version)", printable(c.At),
					printable(c.File)))
			}
		}
		_, _ = fmt.Fprintf(&b, "%s left the kept versions when a path changed between a directory and a file in "+
			"the source (#2195): a kept version holds a file that can't be beside %s: %s. ",
			subject, them, namedListOf(named, len(changed)))
	}
	if len(changed) < len(kept) {
		full := "A full version"
		if len(changed) > 0 {
			full = "For the others: a full version"
		}
		b.WriteString(full + " leaves out the files deleted locally. sync --force " +
			"uploads one. So do a sync or ghostship cycle in place of a chain of two source roots, or of a version " +
			"compacted from one, or of a chain with legacy chunks; a sync, ghostship cycle or upload --incremental in " +
			"place of a chain with a version held rooted (#2141); a ghostship cycle on a version that records a " +
			"relative root; and a ghostship cycle whose cached version was deleted, or whose manifest cache entry " +
			"expired: before v0.52.0 at every expiry, every 30 days, and since then when the entry can't be " +
			"re-validated, because a data object or a manifest it needs is gone, the entry records no chain and the " +
			"writer can't read its manifests, or listing the writer's uploads/ was denied. A dataset that forked " +
			"drops such files with no full version: two agents under one writer id, or two syncs that overlapped, " +
			"each built a version on the same one, and the prune keeps only one of them. ")
	}
	b.WriteString("Restore them from a version this prune removes if they matter, or keep more versions; " +
		"pass --allow-dropping-files to prune them anyway")
	return errors.New(b.String())
}

// mixedCompactions refuses a prune of plan whose compaction would merge a
// kept version's chain of different source roots into one manifest, unless
// allow (#1713 review). compactVersion writes MergeView(chain) with no
// parent and the newest version's root, so MixedSourceRoots, which readers
// judge a chain by, then sees one version; restore refused the chain, and
// would write the compacted one silently, bringing back files a newer
// version replaced. With allow, it says so on out and goes ahead: readers
// see the compacted manifest's files outside its root (OutsideSourceRoot).
func mixedCompactions(ctx context.Context, out io.Writer, plan *manifest.PrunePlan, fetch manifest.ChainFetcher, allow bool) error {
	var mixed []string
	for _, id := range plan.CompactIDs {
		target, err := fetch(ctx, id)
		if err != nil {
			return fmt.Errorf("load compaction target %s: %w", id, err)
		}
		chain, err := manifest.ResolveChain(ctx, target, fetch)
		if err != nil {
			return fmt.Errorf("resolve chain of %s: %w", id, err)
		}
		roots := manifest.MixedSourceRoots(chain)
		if roots == nil {
			continue
		}
		named := make([]string, len(roots))
		for i, r := range roots {
			named[i] = fmt.Sprintf("%s in %s", r.SourcePath, strings.Join(r.UploadIDs, ", "))
		}
		mixed = append(mixed, fmt.Sprintf("upload %s's chain records %d source roots (%s)", id, len(roots),
			strings.Join(named, "; ")))
	}
	if len(mixed) == 0 {
		return nil
	}
	if allow {
		for _, m := range mixed {
			_, _ = fmt.Fprintf(out, "  ⚠️  Compact: %s. --allow-mixed-roots is set, so they are merged into one manifest: "+
				"restore refuses it, and readers warn, without the same flag.\n", m)
		}
		return nil
	}
	return fmt.Errorf("refusing to prune: compacting would merge a chain uploaded from different source directories "+
		"into one manifest with one root, where its versions can no longer be told apart: %s. A restore of it would "+
		"bring back files a newer version replaced, and write an older root's files under their whole path (#1713). "+
		"Re-run with --allow-mixed-roots to compact it anyway; restore then refuses it, and readers warn, without the "+
		"same flag", strings.Join(mixed, "; "))
}

// rebalanceChecksOf is manifest.CheckMemberRebalanced's check of each version
// of chain, the chain of the upload uploadID it compacts, as stored, read
// from bucket and prefix (#1940 design, §6). A check costs requests only for
// a version with files a balance before v0.52.0 moved: HEADs of the
// compaction backups beside the uploads their chunks are under, a GET of
// each one stored, and a HEAD of each chunk the order doesn't clear. One
// that fails warns on warn, and leaves the merge unmarked, as before.
//
// #2432: a version prune's guard checked, by upload ID in guarded, takes
// that check instead, which also read the chunks, and records the files
// --accept-unresolved accepted; it costs no more requests.
func rebalanceChecksOf(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, prefix, uploadID string,
	chain []*manifest.Manifest, guarded map[string]*manifest.MemberRebalanceCheck) []*manifest.MemberRebalanceCheck {
	checks := make([]*manifest.MemberRebalanceCheck, len(chain))
	for i, m := range chain {
		if c := guarded[m.UploadID]; c != nil {
			checks[i] = c
			continue
		}
		c, err := manifest.CheckMemberRebalanced(ctx, s3Client, m, bucket, prefix)
		if err != nil {
			_, _ = fmt.Fprintf(warn, "Warning: couldn't check the files a balance before v0.52.0 moved in upload %s, so the "+
				"compaction of %s isn't marked checked, and verify --deep checks them (#1940): %v\n", m.UploadID, uploadID, err)
			return nil
		}
		checks[i] = c
	}
	return checks
}

// refuseUnrecordedAccepted is the error that stops a compaction of merged,
// the merge of chain, when the prune's guard, whose checks guarded holds by
// upload ID, accepted files of the chain that merged's mark doesn't record
// as unresolved; nil otherwise (#2432 re-review, item 4). The mark isn't
// given when another entry is left that no check cleared, as one of a
// version the guard didn't check can be, and the merge would then read the
// accepted files as clean: the guard said the compaction records them.
func refuseUnrecordedAccepted(merged *manifest.Manifest, chain []*manifest.Manifest,
	guarded map[string]*manifest.MemberRebalanceCheck) error {
	checks := make([]*manifest.MemberRebalanceCheck, len(chain))
	for i, m := range chain {
		checks[i] = guarded[m.UploadID]
	}
	paths := manifest.UnrecordedAccepted(merged, checks)
	if len(paths) == 0 {
		return nil
	}
	return fmt.Errorf("--accept-unresolved accepted %d file(s), such as %s, to be recorded as unresolved in the "+
		"compaction (rebalance_check), but another file of the chain is left that no check cleared, so the compaction "+
		"can't be marked, and would read them as clean: it isn't compacted; run verify --deep on the versions it "+
		"merges, and the prune again", len(paths), paths[0])
}

// preCompactBackupSuffix names the copy compactVersion keeps of a manifest
// it rewrites, beside it. A writer that can't read its manifests takes one
// for a compaction when it re-validates its expired cache entry (#1757
// round 2, expiredListing.throughCompaction).
const preCompactBackupSuffix = manifest.CompactionBackupSuffix

// compactVersion rewrites the upload's manifest as a self-contained (full)
// manifest — the merged effective view of its chain — so pruning its ancestors
// won't strand it. The original manifest object is copied to a
// ".pre-compact.bak" key first, and the rewrite is re-read and checked before
// the caller deletes anything. Plaintext manifests only (callers refuse
// encrypted datasets).
//
// The rewrite records datasetID, the dataset the version was resolved into
// (#1022). A legacy version (written before #521) records none; its dataset is
// its chain root's upload ID, so once compaction cleared its parent it became
// its own dataset: the prune's re-check then always saw a different dataset and
// aborted, and `dataset list` showed the dataset split in two. Its version
// ordinal is kept as recorded: a legacy version has none, and giving the
// compacted one an ordinal would rank it above the newer kept versions.
//
// #1853: the version and the versions it builds on are read again here, each
// with the ETag of the object read, and the rewrite is stored only if the
// version's manifest is still the one read (manifest.IfUnchanged). It merged
// the manifests prune had listed and wrote whatever was stored by then, so a
// balance in between, which stores its rebalanced manifest and deletes the
// chunks it vacated, was overwritten by a manifest that named those chunks,
// and the version's files no longer restored. The rewrite can't be made
// conditional on the ancestors too, so they are checked again once it is
// stored, and when one changed the compaction is undone. Either way the error
// says to run prune again, and prune deletes nothing. warn gets the warnings.
//
// #2470: and the manifests read must be the ones prune listed (listed, the
// listing's sources by upload ID), which its checks judged before any write:
// a balance in between re-keyed an entry the misbalanced guard had accepted,
// and the compaction merged a state no check saw (changedSinceListed). nil
// listed compares nothing.
//
// #1858 review round 3: a version found self-contained already, as another
// prune compacted it meanwhile, isn't compacted again, and compacted is
// false. Compacting it again replaced the other prune's backup, which says
// that prune may still undo its compaction (backupChains). Once the check
// finds the compaction good, or standing, the backup records it
// (markCompactionChecked).
//
// #1858 review round 5: the compaction, its backup and its undo are stored
// at the normalized key, and a manifest of the version at the legacy key is
// removed (pipeline.RemoveLegacyManifests): every rewriter of a manifest
// serializes on that key. Round 4 stored the compaction in place at the
// legacy key, conditional on that key, while a balance of the version
// stored its manifest at the normalized key and then removed the legacy
// one, the compaction: neither write saw the other.
func compactVersion(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, prefix, uploadID, datasetID string,
	notBefore time.Time, guarded map[string]*manifest.MemberRebalanceCheck, listed map[string]manifest.ManifestSource,
	trust pruneTrust) (compacted bool, err error) {
	reads := make(map[string]manifest.ManifestSource)
	fetch := func(ctx context.Context, id string) (*manifest.Manifest, error) {
		m, src, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, nil, bucket, prefix, id, manifest.DownloadOptions{ETag: true})
		if err != nil {
			return nil, err
		}
		reads[id] = src
		return m, nil
	}
	target, err := fetch(ctx, uploadID)
	if err != nil {
		return false, fmt.Errorf("load compaction target %s: %w", uploadID, err)
	}
	if target.PreviousManifestID == "" {
		return false, nil
	}
	// The manifest as read, to store again if the compaction is undone:
	// MergeChain and recordRealChunkSizes may change target.
	original, err := target.ToJSON()
	if err != nil {
		return false, fmt.Errorf("compaction of %s: %w", uploadID, err)
	}
	chain, err := manifest.ResolveChain(ctx, target, fetch)
	if err != nil {
		return false, fmt.Errorf("resolve chain of %s: %w", uploadID, err)
	}
	if err := changedSinceListed(uploadID, chain, reads, listed); err != nil {
		return false, err
	}
	// #1940 design, §6: each version's files a balance before v0.52.0 moved
	// are judged as stored, before the merge, to mark the merge checked.
	checks := rebalanceChecksOf(ctx, warn, s3Client, bucket, prefix, uploadID, chain, guarded)
	merged := manifest.MergeView(chain) // #2728 review round 6, #2747
	if err := unrecordableCompaction(merged, uploadID); err != nil {
		return false, err
	}
	if err := recordRealChunkSizes(ctx, s3Client, bucket, prefix, merged); err != nil {
		return false, fmt.Errorf("compaction of %s: %w", uploadID, err)
	}
	asCompaction(merged, chain, notBefore, bucket, prefix, uploadID, datasetID)
	merged.RebalanceCheck = manifest.CompactionRebalanceCheck(merged, checks, time.Now(), versionpkg.Version)
	if err := refuseUnrecordedAccepted(merged, chain, guarded); err != nil {
		return false, fmt.Errorf("compaction of %s: %w", uploadID, err)
	}
	src := reads[uploadID]
	// #3150: a store that gave no ETag leaves nothing to check against, so
	// the compaction is refused, as the prune's check before it wrote
	// anything refused it of the versions as listed (checkPruneRewrites).
	if err := compactionUnguarded(chain, reads, bucket, prefix); err != nil {
		return false, err
	}

	origKey, origSSE, err := compactionSource(ctx, s3Client, bucket, prefix, uploadID)
	if err != nil {
		return false, err
	}
	// #2614: and the chain, as read here, is one a read trusts, before
	// anything is stored. sse is how its data was found stored, which the
	// compaction is stored as, or, of a chain a trust flag let a version of
	// through, how that version's manifest is stored (trustedSSE).
	sse, err := trust.judgeChain(ctx, warn, chain, merged, reads, origKey, origSSE)
	if err != nil {
		return false, fmt.Errorf("compaction of %s: %w", uploadID, err)
	}
	// #2638 review: and how the manifest read is stored, which an undo of
	// the compaction stores it as again, and its backup, and the backup's
	// checked copy, are stored as (the #2638 review, round 3): stored as
	// the compaction is, under its data's KMS key, a backup of a manifest a
	// read refuses, put back in its place, read as genuine.
	asRead, err := manifestStoredAs(ctx, s3Client, bucket, uploadID, origKey, src)
	if err != nil {
		return false, err
	}
	// The #2697 review, round 4, 2: and as the judgment of the chain found it
	// stored (origSSE), whose key it judged. manifestStoredAs compares
	// ETags, and the same bytes stored again under another key keep theirs:
	// the backup was stored under a key no check saw.
	if !sameStorage(asRead, origSSE) {
		return false, compactionChanged(uploadID, fmt.Errorf("s3://%s/%s is stored %s now, and was stored %s when "+
			"prune judged how to store its backup", bucket, origKey, storageOf(asRead), storageOf(origSSE)))
	}
	storedUnder := manifest.StoredUnder(sse)
	// #1858 review round 5: the compaction is stored at the normalized key,
	// with If-None-Match when the version was read at the legacy one, as a
	// balance stores its rebalanced manifest (#1791): so of the two, the one
	// that lands second fails, whichever it is. The backup is beside it.
	current := manifest.UploadKey(prefix, uploadID, manifest.ManifestFileNameGZ)
	bakKey := current + preCompactBackupSuffix
	run := rand.Text() // this prune's compaction run (compactionRunMetaKey)
	bakETag, err := storeCompactionBackup(ctx, warn, s3Client, bucket, uploadID, origKey, bakKey, run, src, asRead)
	if err != nil {
		return false, err
	}
	checked := func() { markCompactionChecked(ctx, warn, s3Client, bucket, bakKey, bakETag, asRead) }
	var sent manifest.SentObject
	if err := merged.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(src), manifest.RecordSent(&sent),
		storedUnder); err != nil {
		return false, compactedWriteFailed(ctx, warn, s3Client, bucket, bakKey, uploadID, run, src, &sent, err)
	}
	// #1858 review round 5: and the version's manifest a release before
	// #1012 stored at the legacy key goes, as balance removes it (#1171), so
	// the version has one manifest. RemoveLegacyManifests stores the
	// compaction again when the normalized key doesn't read back as it: on a
	// store that keeps both keys' bodies in one file, where deleting the
	// legacy key deletes it too, and on any store once another command has
	// stored a manifest there. Until it is gone the compaction isn't checked,
	// so a failure keeps the backup pending.
	// #1858 review round 6: so the restore is on condition that the
	// compaction is still the object there. A balance that read the
	// compaction stored its manifest between RemoveLegacyManifests' HEAD and
	// its read-back, and a plain restore wrote the compaction over it: the
	// balance's new chunks were named by nothing, and the compaction named
	// the chunks the balance deleted. Now the balance's manifest stands, and
	// the compaction is unchecked; the error doesn't say to store the backup
	// over that manifest, which names what the balance stored.
	// #1858 review round 7: and no failure of that restore says to store
	// the backup at the version's key, as compactionUnchecked does: another
	// command's manifest may be there, whenever the restore fails.
	if origKey != current {
		stored := manifest.ManifestSource{Bucket: sent.Bucket, Key: sent.Key, ETag: sent.ETag}
		var restoring bool
		// #1981 review, F5: the restore is the compaction's latest write. An
		// SSE-KMS bucket gives it another ETag, and the errors below gave
		// the first's, which no object has then.
		var again manifest.SentObject
		// The #3184 review, round 1: the restore is on condition of the
		// compaction's ETag, so with none for it nothing is deleted that it
		// would put back.
		if _, err := pipeline.RemoveLegacyManifests(ctx, s3Client, bucket, prefix, uploadID, current,
			func(ctx context.Context) error {
				restoring = true
				return merged.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(stored), manifest.RecordSent(&again),
					storedUnder)
			}, pipeline.UnlessRestorable(unrestorableWrite(stored, "the compaction of "+uploadID))); err != nil {
			cause := fmt.Errorf("remove the manifest of %s a release before v0.44.0 stored at s3://%s/%s: %w",
				uploadID, bucket, origKey, err)
			if restoring {
				return false, compactionNotRestored(uploadID, bucket, current, bakKey, cause)
			}
			return false, compactionUnchecked(uploadID, run, bucket, bakKey, &sent, cause)
		}
		if restoring {
			sent = again
		}
	}
	// Verify: the rewrite must re-read and be self-contained. #1858 review
	// round 2: a re-read that fails leaves the versions it merges unchecked,
	// and it returned without a word of the backup.
	// #1858 review round 4: and its backup doesn't record a check, as the
	// error says to store it again if a version was rewritten.
	check, err := manifest.DownloadFromS3(ctx, s3Client, bucket, prefix, uploadID)
	if err != nil {
		return false, compactionUnchecked(uploadID, run, bucket, bakKey, &sent, fmt.Errorf("re-read compacted manifest: %w",
			err))
	}
	if check.PreviousManifestID != "" {
		return false, fmt.Errorf("compacted manifest %s is still chained after rewrite", uploadID)
	}
	if check.DatasetID != datasetID {
		return false, fmt.Errorf("compacted manifest %s records dataset %q after rewrite, want %q", uploadID, check.DatasetID, datasetID)
	}
	if err := undoIfAncestorChanged(ctx, warn, s3Client, bucket, prefix, bakKey, uploadID, run, chain[1:], reads, &sent, original,
		check, checked, sse, asRead); err != nil {
		return false, err
	}
	return true, nil
}

// unrecordableCompaction refuses merged, the merged view of upload
// uploadID's chain, as a compaction of it when it holds a key a compacted
// manifest can't name: a full key a direct upload before v0.31.0 recorded
// (#1637), which only its own format reads as such, so written into this one
// some would name another object; or a file an older version stored, before
// v0.52.0, under the prefix with its "//" or "." or ".." collapsed (#2052),
// whose key is read only for the version whose upload ID it holds (#2088
// review, H1).
func unrecordableCompaction(merged *manifest.Manifest, uploadID string) error {
	if paths := manifest.UnrecordableFullKeys(merged); len(paths) > 0 {
		return fmt.Errorf("compaction of %s: %d file(s) a direct upload before v0.31.0 stored, such as %s, "+
			"are at keys a compacted manifest can't name, so it isn't compacted", uploadID, len(paths), paths[0])
	}
	if paths := manifest.UnrecordableCleanedKeys(merged); len(paths) > 0 {
		return fmt.Errorf("compaction of %s: %d file(s) an older version stored before v0.52.0 under the "+
			"prefix with its // or . or .. collapsed, such as %s, are at keys a compacted manifest can't name, so it "+
			"isn't compacted", uploadID, len(paths), paths[0])
	}
	return nil
}

// compactionUnguarded returns the refusal of the compaction of chain[0], a
// version under prefix in bucket, of chain, its versions as read (reads, by
// upload ID), when one was read with no ETag (#3150). The compaction is
// stored on condition that the version's manifest is still the one read
// (manifest.IfUnchanged), and each version it merges is checked again once
// it is stored (undoIfAncestorChanged), both by their ETags. With none,
// there was nothing to check against: prune warned, stored the compaction
// with a plain write, over what another command, such as balance, stored
// meanwhile, and didn't check the version it merged again. A prune checks
// it before it writes anything, in a dry run too (checkPruneRewrites), and the
// compaction again of the versions as it reads them.
func compactionUnguarded(chain []*manifest.Manifest, reads map[string]manifest.ManifestSource, bucket,
	prefix string) error {
	id := chain[0].UploadID
	at := &manifest.Manifest{Bucket: bucket, Prefix: prefix, UploadID: id} // where it is stored (asCompaction)
	err := reads[id].CheckRewrite(at, false)
	for _, a := range chain[1:] {
		if src := reads[a.UploadID]; err == nil && !manifest.ETagGiven(src.ETag) {
			err = fmt.Errorf("the store gave no ETag for s3://%s/%s, the manifest of version %s, which the compaction "+
				"merges, when it was read, so whether another command, such as balance, stored it again meanwhile "+
				"can't be checked. S3 gives an ETag for every read; an endpoint in front of it that drops the ETag "+
				"header, as a proxy or an S3-compatible store may, has to pass it on", bucket, src.Key, a.UploadID)
		}
	}
	if err != nil {
		return fmt.Errorf("compacting upload %s is refused, so nothing of it is stored: %w", id, err)
	}
	return nil
}

// asCompaction makes merged, the merged view of upload uploadID's chain, the
// compaction prune stores of it in bucket under prefix: self-contained, a
// full version, of dataset datasetID (#1022), that records it is a
// compaction (#2665 review, round 6: manifest.CompactionRecord).
//
// #2706: and the newest CreatedAt of chain, the versions it merges, newest
// first, which selectAsOf counts it from. It keeps the version's own
// CreatedAt, so after a writer's clock stepped back, a compaction of a
// version recorded before the one it built on was taken by a date between
// the two, though it holds the later one's changes.
//
// #3005: or notBefore, when that is later: the time the version counted
// from before the prune (manifest.PrunePlan.NotBefore), which follows a
// full version of chain to the version it replaced, which chain doesn't
// hold. The zero time adds nothing.
func asCompaction(merged *manifest.Manifest, chain []*manifest.Manifest, notBefore time.Time, bucket, prefix, uploadID,
	datasetID string) {
	newest := merged.NewestCreatedAt()
	for _, m := range chain {
		if at := m.NewestCreatedAt(); at.After(newest) {
			newest = at
		}
	}
	if notBefore.After(newest) {
		newest = notBefore
	}
	merged.PreviousManifestID = ""
	merged.SyncType = manifest.SyncTypeFull
	merged.Bucket, merged.Prefix, merged.UploadID = bucket, prefix, uploadID
	merged.DatasetID = datasetID
	merged.Compaction = &manifest.CompactionRecord{CompactedAt: time.Now().UTC(), CargoshipVersion: versionpkg.Version,
		NewestCreatedAt: newest.UTC()}
}

// compactionRunMetaKey is the metadata key by which a .pre-compact.bak
// records which compaction stored it, by a value drawn for that compaction
// (#1905), until its check replaces it (compactionMetaKey).
const compactionRunMetaKey = "cargoship-compaction-run"

// storeCompactionBackup copies the manifest of upload id at origKey, which
// prune read as src, to bakKey, its backup beside the compaction, and
// returns the backup's ETag. The copy is of the manifest read, or there is
// none (#1853), and is stored as that manifest is (setBackupSSE, of sse,
// manifestStoredAs: the #2638 review, round 3).
//
// #1905: it is stored only where there is no backup now (If-None-Match),
// and records which compaction stored it (compactionRunMetaKey). Two prunes
// compacting one version shared the key: the second's copy replaced the
// first's, and when its write then lost, it removed the backup, the first's,
// while the first could still undo its compaction. So a prune that finds a
// backup there doesn't compact the version, and one removes only a backup it
// stored. A backup that records this compaction is an earlier attempt of
// this copy, whose answer was lost.
//
// #3138: a store that doesn't implement the condition (NotImplemented)
// fails the backup with manifest.ErrConditionalWritesUnsupported, and the
// prune compacts nothing. It got the copy without the condition, so a second
// prune's backup replaced the first's.
func storeCompactionBackup(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, id, origKey, bakKey, run string,
	src manifest.ManifestSource, sse manifest.StoredSSE) (string, error) {
	backup := &s3.CopyObjectInput{
		Bucket:            aws.String(bucket),
		CopySource:        aws.String(bucket + "/" + origKey),
		Key:               aws.String(bakKey),
		IfNoneMatch:       aws.String("*"),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata:          map[string]string{compactionRunMetaKey: run},
		ContentType:       aws.String("application/json"),
		ContentEncoding:   aws.String("gzip"),
	}
	if origKey == src.Key && manifest.ETagGiven(src.ETag) {
		backup.CopySourceIfMatch = aws.String(src.ETag)
	}
	if err := setBackupSSE(ctx, s3Client, bucket, origKey, sse, backup); err != nil {
		return "", err
	}
	copied, err := s3Client.CopyObject(ctx, backup)
	var apiErr smithy.APIError
	if err != nil && errors.As(err, &apiErr) && apiErr.ErrorCode() == "NotImplemented" {
		// The #3146 review, round 2: the 501 is the answer to the copy's
		// last attempt only. An earlier one, whose answer was lost, may have
		// stored the backup, which marks no compaction and stops the next
		// prune, so this run's own goes. Round 3: and one may land after
		// that, so the error names this run's, and how to delete it.
		removeOwnBackup(ctx, warn, s3Client, bucket, bakKey, run)
		return "", unsupportedBackupCopy(bucket, bakKey, run, err)
	}
	if err == nil {
		if copied.CopyObjectResult == nil {
			return "", nil
		}
		return aws.ToString(copied.CopyObjectResult.ETag), nil
	}
	if !errors.As(err, &apiErr) || (apiErr.ErrorCode() != "PreconditionFailed" && apiErr.ErrorCode() != "ConditionalRequestConflict") {
		return "", fmt.Errorf("back up manifest before compaction: %w", err)
	}
	// 412 is the manifest changed since it was read, or a backup is there;
	// 409 is another conditional write of the backup in progress.
	failed := fmt.Errorf("back up manifest before compaction: %w", err)
	if backup.CopySourceIfMatch != nil {
		head, herr := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(origKey)})
		switch {
		case manifest.IsNotFound(herr) || (herr == nil && !manifest.SameETag(aws.ToString(head.ETag), src.ETag)):
			// #1948 review round 2: an attempt of the copy may have been
			// stored before the manifest changed, its answer lost, so the
			// retry's 412 is for this run's own backup, which stays beside
			// a version that isn't compacted unless it is removed.
			removeOwnBackup(ctx, warn, s3Client, bucket, bakKey, run)
			return "", compactionChanged(id, failed)
		case herr != nil:
			return "", fmt.Errorf("%w (and reading s3://%s/%s again, to tell why, failed: %v)", failed, bucket, origKey, herr)
		}
	}
	head, herr := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(bakKey)})
	switch {
	case manifest.IsNotFound(herr):
		// #1948 review round 2: a backup was there, or being stored, and is
		// gone: the prune that stored it removed it.
		return "", fmt.Errorf("another prune was storing, or removing, the backup s3://%s/%s, which a prune stores "+
			"first, and it is gone now, so this prune doesn't compact upload %s, and deletes nothing. Run prune "+
			"again: %w", bucket, bakKey, id, failed)
	case herr != nil:
		return "", fmt.Errorf("%w (and reading s3://%s/%s, to tell whether another prune's backup is there, failed: %v)",
			failed, bucket, bakKey, herr)
	case head.Metadata[compactionRunMetaKey] == run:
		return aws.ToString(head.ETag), nil
	}
	return "", leftoverBackupError(id, bucket, origKey, bakKey, head.Metadata[compactionRunMetaKey],
		aws.ToTime(head.LastModified), failed)
}

// unsupportedBackupCopy is the error of the backup copy to bakKey of prune
// run, run, that the store answered 501 (err): it doesn't support the
// copy's If-None-Match (#3138). The 501 answers only the copy's last
// attempt, and an earlier one, whose answer was lost, can land after it,
// and after removeOwnBackup (the #3146 review, round 3). Such a backup marks
// no compaction, as this prune compacted none, and while it is there no
// prune compacts the version. So the error names it by the run it records,
// and says how to delete it only if it records this run (ownBackupAdvice).
func unsupportedBackupCopy(bucket, bakKey, run string, err error) error {
	return fmt.Errorf("back up manifest before compaction: %w: the store refused the conditional copy to s3://%s/%s, "+
		"but that answers only its last attempt, and an earlier one, whose answer was lost, may have stored the "+
		"backup, or may yet: this prune removed what it found of its own, but a backup that records %s=%s, this "+
		"prune's, may still appear there. It marks no compaction, as this prune compacted nothing, and while it is "+
		"there no prune compacts the version. If one does, %s: %w", manifest.ErrConditionalWritesUnsupported, bucket,
		bakKey, compactionRunMetaKey, run, ownBackupAdvice(bucket, bakKey, run), err)
}

// ownBackupAdvice says how to delete the backup at bakKey only if its
// metadata records run, a prune's (compactionRunMetaKey): two plain
// commands, and the comparison between them in words (the #3146 review,
// round 4). It was one POSIX test, `[ "$(aws s3api head-object … --query
// 'Metadata."cargoship-compaction-run"' …)" = RUN ] && …`, which
// PowerShell doesn't run (#2046), and whose --query is case-sensitive: a
// store that sends the metadata as X-Amz-Meta-Cargoship-Compaction-Run, as
// stores that answer 501 do, had it print None, and delete nothing.
func ownBackupAdvice(bucket, bakKey, run string) string {
	return fmt.Sprintf("read its metadata (`aws s3api head-object --bucket %s --key %s`). If its Metadata has %s, in "+
		"any letter case, equal to %s, it is this prune's: delete it (`aws s3 rm %s`). Otherwise leave it alone: it "+
		"belongs to another run", shellArg(bucket), shellArg(bakKey), compactionRunMetaKey, run,
		shellArg("s3://"+bucket+"/"+bakKey))
}

// leftoverBackupError is the error of a prune that finds the backup at
// bakKey, which another run stored, beside upload id, whose manifest at
// origKey is still the one it read, which builds on the version before it
// (the backup's copy failed, failed): another prune is compacting it, or
// one left the backup, which then marks no compaction (backupRule, the
// review of #2665, round 7). It said to copy the backup elsewhere and
// delete it whatever the manifest there. run is the prune run the backup
// records (compactionRunMetaKey), which the error names, so that a backup a
// failed prune's error named as its own, which may land after it (the
// #3146 review, round 3), is told by it.
func leftoverBackupError(id, bucket, origKey, bakKey, run string, at time.Time, failed error) error {
	by := ""
	if run != "" {
		by = fmt.Sprintf(", %s=%s", compactionRunMetaKey, run)
	}
	return fmt.Errorf("another prune is compacting upload %s: the backup it stores first, s3://%s/%s, is there "+
		"(LastModified %s%s), so this prune doesn't compact the version, and deletes nothing. Run prune again once "+
		"that prune is done. If none is running, the backup is left over: one whose %s a failed prune's error named "+
		"as its own is that prune's. %s. Then run prune again: %w", id, bucket, bakKey,
		at.UTC().Format(time.RFC3339), by, compactionRunMetaKey, backupRule(bucket, origKey, bakKey, seenParent, ""),
		failed)
}

// removeOwnBackup removes the backup at bakKey if this run, run, stored it,
// as its metadata records (#1948 review round 2), and warns when it can't
// tell.
func removeOwnBackup(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, bakKey, run string) {
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(bakKey)})
	switch {
	case manifest.IsNotFound(err):
		return
	case err != nil:
		_, _ = fmt.Fprintln(warn, ownBackupUnknownWarning(bucket, bakKey, run, err))
		return
	case head.Metadata[compactionRunMetaKey] == run:
		removeCompactionBackup(ctx, warn, s3Client, bucket, bakKey)
	}
}

// ownBackupUnknownWarning is the warning of a prune, run, that can't read
// the backup at bakKey (err) to tell whether it stored it, by an attempt
// whose answer was lost. Its own marks nothing, as it compacted nothing;
// another prune's is judged by the version's manifest, beside which it is
// (backupRule, the review of #2665, round 7).
func ownBackupUnknownWarning(bucket, bakKey, run string, err error) string {
	return fmt.Sprintf("Warning: couldn't read s3://%s/%s to tell whether this prune stored it, by an attempt whose "+
		"answer was lost: %v. If no other prune is compacting the version, and its metadata (`aws s3api head-object "+
		"--bucket %s --key %s`) records %s=%s, this prune's, delete it: this prune compacted nothing, and a writer "+
		"that can't read its manifests takes it to mean the version is compacted. Any other is another prune's. %s",
		bucket, bakKey, err, shellArg(bucket), shellArg(bakKey), compactionRunMetaKey, run,
		backupRule(bucket, strings.TrimSuffix(bakKey, preCompactBackupSuffix), bakKey, seenUnknown, ""))
}

// changedSinceListed returns the refusal of the compaction of upload id when
// a version of chain, as read (reads), isn't the manifest prune listed
// (listed, by upload ID), which its checks, #2432's misbalanced guard among
// them, judged (#2470). A balance --execute between the two re-keys an entry
// of a version the guard accepted, and the compaction was built from, and
// stored, a manifest state no check saw. A version listed with no ETag isn't
// compared, and one read with none is refused (compactionUnguarded). One read
// at another key than it was listed at changed (#2525 review, G1): the
// listing and the compaction read each version's keys in the same order
// (manifestReadOrder), going on past one only when nothing is there, and a
// balance of a version a release before v0.44.0 stored at
// "<prefix>//uploads/" (#1012) stores its manifest at the normalized key and
// removes the legacy one (#1171).
func changedSinceListed(id string, chain []*manifest.Manifest, reads, listed map[string]manifest.ManifestSource) error {
	for _, m := range chain {
		was, ok := listed[m.UploadID]
		now := reads[m.UploadID]
		if !ok || (was.Key == now.Key && (!manifest.ETagGiven(was.ETag) || !manifest.ETagGiven(now.ETag) ||
			manifest.SameETag(was.ETag, now.ETag))) {
			continue
		}
		how := fmt.Sprintf("ETag %s when listed, %s now", was.ETag, now.ETag)
		if was.Key != now.Key {
			how = fmt.Sprintf("listed at %s, read at %s", was.Key, now.Key)
		}
		cause := fmt.Errorf("upload %s's manifest isn't the one prune checked (%s)", m.UploadID, how)
		if m.UploadID == id {
			return compactionChanged(id, cause)
		}
		// #2525 review: it is a version the compaction merges that
		// changed, not the compacted version's own manifest, which is as it
		// was.
		return fmt.Errorf("the manifest of version %s, which compacting upload %s merges, changed after prune checked "+
			"it (another command, such as balance, rewrote it), so the compaction isn't stored, and upload %s's "+
			"manifest is as it was; run prune again to plan against the versions as they are now: %w", m.UploadID, id,
			id, cause)
	}
	return nil
}

// pruneTrust is how dataset prune judges the manifests it acts on (#2614), as
// a read of the dataset judges them: with chainJudge, which balance shares,
// and --trust-plaintext-manifest.
//
// Its judge takes no --trust-manifest-key. A key it trusts decides only a
// version read sealed (ManifestKeyError marks an encrypted manifest), and
// prune refuses every one before it judges anything
// (refuseForgedPruneVersion, encryptedPruneRefusal), so the flag would be
// taken and do nothing. Prune's flag of that name is keyContinuity's
// (#2657): the key a kept chain's data is under, taken as the dataset's. Nor
// does it read a version under the rooted prefix, as sync and balance do:
// prune refuses a chain with a version held rooted before it plans
// (refuseRootedPrune), and judges the chains it plans, from its listing.
type pruneTrust struct {
	judge *chainJudge
	// judged holds each chain judged on this run, by the upload ID of its
	// newest version (judgeOnce).
	judged map[string]judgedChain
	// keys are the KMS keys the operator vouches for, which a compaction
	// stored as its manifest is may be stored under (the #2697 review).
	keys *pruneKeys
	// trusted is --trust-manifest-key's keys, which keyContinuity takes as
	// the dataset's (#2657), and a compaction may be stored under when its
	// chain's base doesn't show its key (refuseUnbasedKey; #2752).
	trusted pruneDataKeys
}

// judgedChain is a version chain pruneTrust judged: the guard that judged
// it, the versions' upload IDs, newest first, and the manifest object each
// was read from.
type judgedChain struct {
	g    *manifest.ManifestStorageGuard
	ids  []string
	srcs []manifest.ManifestSource
}

// newPruneTrust returns the pruneTrust of the dataset under prefix in
// bucket: plaintext is --trust-plaintext-manifest, kmsClient, when there is
// one, resolves aliases, and keys are the KMS keys the operator vouches for
// (pruneKeys); nil is none but the bucket's default encryption's.
func newPruneTrust(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string, plaintext bool,
	keys *pruneKeys) pruneTrust {
	if keys == nil {
		keys = newPruneKeys(s3Client, kmsClient, bucket)
	}
	return pruneTrust{judge: newChainJudge(s3Client, kmsClient, bucket, prefix, plaintext, nil),
		judged: map[string]judgedChain{}, keys: keys}
}

// refuseWritersKey refuses to store what, merged, a compaction, or its
// backup, under KMS key key, the key S3 reports the manifest at s3://bucket/at
// stored under, when none of the data the compaction names is under a KMS
// key, unless the operator vouches for key (pruneKeys.vouches; the #2697
// review). When whether the operator vouches for key can't be told for a
// failure that may pass (the #2697 review, round 5, 4), that is the error,
// the run's, not a *writersKeyError.
func (t pruneTrust) refuseWritersKey(ctx context.Context, what string, merged *manifest.Manifest, at,
	key string) error {
	ok, why, err := t.keys.vouches(ctx, key, merged.UploadID)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return &writersKeyError{what: what, upload: merged.UploadID, bucket: t.judge.bucket, at: at, key: key, why: why}
}

// compactionKey is g.CompactionKey of merged, or with again, before the
// compaction is stored, g.CompactionKeyAgain, which HEADs each object again
// (the #2638 review, round 7, 1). Found once before the plan and kept for
// the store, the key was read before data stored over meanwhile: under the
// key of the manifest --trust-plaintext-manifest let through, the
// compaction was stored under that key too, and every read after trusted
// it with no flag.
func compactionKey(ctx context.Context, g *manifest.ManifestStorageGuard, merged *manifest.Manifest,
	again bool) (string, manifest.ObjectEncryption, bool, error) {
	if again {
		return g.CompactionKeyAgain(ctx, merged)
	}
	return g.CompactionKey(ctx, merged)
}

// judgeOnce judges chain, newest first, read from srcs, as chainJudge does,
// and returns the guard that judged it: the one that judged it before on
// this run, when the chain of its newest version was judged as read from
// the same manifest objects, each with the ETag it has now (the #2638
// review, round 6, 5). judgeKept judges a chain it compacts twice, and the
// compaction a third time as it reads the chain again, and each time HEADed
// what the one before had, so a version cost three times what the help
// says. A chain read from a manifest object S3 gave no ETag for is judged
// again: nothing shows it is the one judged.
func (t pruneTrust) judgeOnce(ctx context.Context, warn io.Writer, chain []*manifest.Manifest,
	srcs map[string]manifest.ManifestSource) (*manifest.ManifestStorageGuard, error) {
	id := chain[0].UploadID
	if j, ok := t.judged[id]; ok && j.sameAs(chain, srcs) {
		return j.g, nil
	}
	g, err := t.judge.judge(ctx, warn, chain, srcs, pruneKept)
	if err != nil {
		return nil, err
	}
	if t.judged != nil {
		j := judgedChain{g: g}
		for _, m := range chain {
			j.ids = append(j.ids, m.UploadID)
			j.srcs = append(j.srcs, srcs[m.UploadID])
		}
		t.judged[id] = j
	}
	return g, nil
}

// sameAs reports whether chain, read from srcs, is the chain j judged: the
// same versions, each read from the same manifest object, whose ETag S3
// gave both times and is the same.
func (j judgedChain) sameAs(chain []*manifest.Manifest, srcs map[string]manifest.ManifestSource) bool {
	if len(chain) != len(j.ids) {
		return false
	}
	for i, m := range chain {
		now, was := srcs[m.UploadID], j.srcs[i]
		if m.UploadID != j.ids[i] || now.Key != was.Key || !manifest.SameETag(now.ETag, was.ETag) {
			return false
		}
	}
	return true
}

// pruneKept names the chain a refusal of judgeKept's is of.
var pruneKept = chainRole{name: "a version this prune keeps"}

// judgeKept refuses the prune of dataset datasetID when the chain of a
// version of keep, the versions it keeps, isn't one a read of it trusts
// (#2614): judged as sync judges the chain it builds on (chainJudge),
// against how its data is stored, which reads no data. The plan merges each
// such chain into one manifest, which the compaction stores under the
// dataset's key, and deletes the data of the versions it removes that no
// kept version names, on the chain's word. A version planted with PutObject
// alone at the head, tombstoning files, had their data deleted, and its
// compaction then passed verify --deep. Each chain is judged once: a
// version another kept version builds on is judged in that one's chain.
//
// Then, for each of compact, the versions the plan compacts, it finds how
// the compaction is to be stored (storedSSE), and refuses the prune when it
// can't be told (#2614 review): the compaction found it only once it began,
// so a prune whose dry run passed failed partway, its earlier compactions
// stored. Now a prune refuses up front, in a dry run too, or stores each. fetch reads a version from the listing,
// and sources holds the manifest object each was read from. warn gets the
// guard's notes.
func (t pruneTrust) judgeKept(ctx context.Context, warn io.Writer, datasetID string, keep []*manifest.Manifest,
	compact []string, fetch manifest.ChainFetcher, sources map[string]manifest.ManifestSource) error {
	chainOf := func(m *manifest.Manifest) ([]*manifest.Manifest, error) {
		chain, err := t.judge.resolve(ctx, m, sources, fetch)
		if err != nil {
			return nil, fmt.Errorf("refusing to prune dataset %s, so nothing was changed: the version chain of kept "+
				"version %s, which prune judges before it plans, can't be resolved: %w", datasetID, m.UploadID, err)
		}
		return chain, nil
	}
	builtOn := map[string]bool{}
	kept := map[string]*manifest.Manifest{}
	for _, m := range keep {
		builtOn[m.PreviousManifestID] = true
		kept[m.UploadID] = m
	}
	for _, m := range keep {
		if builtOn[m.UploadID] {
			continue
		}
		chain, err := chainOf(m)
		if err != nil {
			return err
		}
		if _, err := t.judgeOnce(ctx, warn, chain, sources); err != nil {
			return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: the version chain of kept "+
				"version %s isn't one a read trusts, and prune would merge it into one manifest, store that under "+
				"the dataset's key, and delete the data of the versions it removes on its word: %w", datasetID,
				m.UploadID, err)
		}
	}
	for _, id := range compact {
		m := kept[id]
		if m == nil {
			continue
		}
		chain, err := chainOf(m)
		if err != nil {
			return err
		}
		g, err := t.judgeOnce(ctx, warn, chain, sources)
		if err != nil {
			// The #2638 review, round 5 (nit): a refusal of the chain, as
			// the loop above words one.
			return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: the version chain of kept "+
				"version %s, which the prune compacts, isn't one a read trusts, and prune would merge it into one "+
				"manifest, store that under the dataset's key, and delete the data of the versions it removes on "+
				"its word: %w", datasetID, id, err)
		}
		// The compaction as it will be stored, of the chain as listed:
		// MergeChain copies what it changes. Of a chain a trust flag let a
		// version of through, as that version's manifest is stored, which a
		// HEAD of it tells (trustedSSE; the #2638 review, round 5, B1).
		merged := manifest.MergeChain(chain)
		asCompaction(merged, chain, time.Time{}, t.judge.bucket, t.judge.prefix, id, datasetID) // its time isn't judged
		var origKey string
		var origSSE manifest.StoredSSE
		if origKey, origSSE, err = compactionSource(ctx, t.judge.s3, t.judge.bucket, t.judge.prefix, id); err == nil {
			_, err = t.compactionSSE(ctx, g, merged, sources, origKey, origSSE, false)
		}
		var writers *writersKeyError
		var unbased *baseKeyError // #2752
		if errors.As(err, &writers) || errors.As(err, &unbased) {
			return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: kept version %s is compacted, "+
				"and %w", datasetID, id, err)
		}
		if err != nil {
			return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: how to store the compaction of "+
				"kept version %s can't be told: %w", datasetID, id, err)
		}
	}
	return nil
}

// judgeChain judges chain, the versions of the upload prune compacts as the
// compaction read them (srcs), newest first, as judgeKept judges a kept
// version's chain, and returns how merged, its compaction, is to be stored
// (storedSSE), its manifest being at origKey, stored as origSSE says
// (compactionSource) (#2614): of a chain a trust
// flag let a version of through on this run (trustUsed), as that version's
// manifest is stored (trustedSSE; the #2638 review, rounds 4 and 5). warn
// gets the guard's notes.
func (t pruneTrust) judgeChain(ctx context.Context, warn io.Writer, chain []*manifest.Manifest, merged *manifest.Manifest,
	srcs map[string]manifest.ManifestSource, origKey string, origSSE manifest.StoredSSE) (manifest.StoredSSE, error) {
	g, err := t.judgeOnce(ctx, warn, chain, srcs)
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("its version chain, as read again to compact it, isn't one a "+
			"read trusts, so it isn't compacted: %w", err)
	}
	sse, err := t.compactionSSE(ctx, g, merged, srcs, origKey, origSSE, true)
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("%w, so it isn't compacted", err)
	}
	return sse, nil
}

// compactionSSE returns how prune stores merged, the compaction of the chain
// g judged, the version's manifest being at origKey, stored as origSSE says
// (compactionSource): as storedSSE finds,
// or, when a trust flag let a version of the chain through on this run, as
// trustedSSE finds. again is set just before the compaction is stored, which
// reads the key of its data again (compactionKey).
func (t pruneTrust) compactionSSE(ctx context.Context, g *manifest.ManifestStorageGuard, merged *manifest.Manifest,
	srcs map[string]manifest.ManifestSource, origKey string, origSSE manifest.StoredSSE, again bool) (manifest.StoredSSE,
	error) {
	if trustUsed(g) {
		return t.trustedSSE(ctx, g, merged, srcs, origKey, origSSE, again)
	}
	return t.storedSSE(ctx, g, merged, origKey, origSSE, again)
}

// trustedSSE returns how prune stores merged, the compaction of a chain g let
// a version of through on request on this run (trustUsed), the version's
// manifest being at origKey, stored as origSSE says: as the manifest
// of the newest version it let through is stored, read from its object in
// srcs, with SSE-S3 kept explicit (manifestStoredAs), and never under the
// KMS key of the compaction's data (the #2638 review, round 5, B1). The
// compaction carries what that version records, its tombstones too. Stored
// as the chain's head is, which is under its data's key when the head is
// genuine, the compaction of a planted version under a genuine head was
// trusted by every read after, with no flag. Where that manifest is under
// the KMS key a read of the compaction judges it by (CompactionKey), or
// under a key and that one can't be shown (keyUnshown), as when the flag let
// it through for data stored over, the compaction is stored with SSE-S3,
// which a read without the flag refuses over data under a KMS key. It is an
// error when that manifest was stored again since it was read, when S3
// reports no encryption for it, as a store may that reports none: stored as
// the bucket stores objects by default, the compaction could be under its
// data's key; and when CompactionKey fails otherwise (the #2638 review,
// round 6, 2), there, and where the manifest at origKey is under a KMS key
// (the #2697 review, round 2, 2). Where the chain's data is under more than one key
// (manifest.CompactionKeysError), the compaction is stored with SSE-S3 when
// that manifest is under any of them (round 8, 1). Where what CompactionKey
// found shows the keys of the data (dataUnder), none included, and that
// manifest, or the one at origKey, which the compaction's backup is stored
// as, is under a KMS key none of the data is under, it is a *writersKeyError
// unless the operator vouches for that key (refuseWritersKey; the #2697
// review, 3 and 4), and so for the one at origKey under a KMS key where the
// key of the data can't be shown (keyUnshown; round 3, 1), and for either
// where nothing shows it, as for a sealed chain (trustedUnder; round 5, 3).
func (t pruneTrust) trustedSSE(ctx context.Context, g *manifest.ManifestStorageGuard, merged *manifest.Manifest,
	srcs map[string]manifest.ManifestSource, origKey string, origSSE manifest.StoredSSE, again bool) (manifest.StoredSSE,
	error) {
	ids := g.TrustedPlaintext()
	if len(ids) == 0 {
		// Prune takes no --trust-manifest-key, and refuses an encrypted
		// version before it judges any (refuseForgedPruneVersion).
		return manifest.StoredSSE{}, errors.New("a trust flag let a version of its chain through, and prune can't " +
			"tell which, to store the compaction as that version's manifest is stored")
	}
	id := ids[0]
	src, ok := srcs[id]
	if !ok || src.Key == "" {
		return manifest.StoredSSE{}, fmt.Errorf("--trust-plaintext-manifest let the manifest of upload %s through, "+
			"which prune stores the compaction as, and that manifest's object isn't known", id)
	}
	sse, err := manifestStoredAs(ctx, t.judge.s3, t.judge.bucket, id, src.Key, src)
	if err != nil {
		return manifest.StoredSSE{}, err
	}
	at := "s3://" + t.judge.bucket + "/" + src.Key
	if sse.Algorithm == "" {
		return manifest.StoredSSE{}, fmt.Errorf("--trust-plaintext-manifest let the manifest of upload %s, %s, "+
			"through, which prune stores the compaction as, and S3 reports no encryption for it: stored as the "+
			"bucket stores objects by default, the compaction could be under its data's KMS key, which every read "+
			"after would trust with no flag. Store that manifest again with the encryption it is to have "+
			"(SSE-S3), and prune again", id, at)
	}
	// What CompactionKey finds of the data the compaction names, asked once,
	// when a manifest is under a KMS key.
	var data struct {
		asked   bool
		enc     manifest.ObjectEncryption
		unkeyed bool
		err     error
	}
	found := func() (manifest.ObjectEncryption, bool, error) {
		if !data.asked {
			data.asked = true
			_, data.enc, data.unkeyed, data.err = compactionKey(ctx, g, merged, again)
		}
		return data.enc, data.unkeyed, data.err
	}
	stored := sse
	if sse.KMS() {
		enc, unkeyed, kerr := found()
		var err error
		if stored, err = trustedStoredSSE(sse, enc, kerr); err != nil {
			// The #2638 review, round 6, 2: a HEAD that failed otherwise
			// (throttled, a 5xx, the run cancelled) shows nothing of the
			// key, and an SSE-S3 compaction over it, which no flag asked
			// for, would be as silent as the fault.
			return manifest.StoredSSE{}, fmt.Errorf("--trust-plaintext-manifest let the manifest of upload %s, %s, "+
				"through, and how to store the compaction so it isn't under the KMS key of its data can't be told: %w",
				id, at, err)
		}
		// The #2697 review, 3: and not under that manifest's key, when only
		// whoever stored it vouches for it. Round 5, 3: nor where nothing
		// shows the data's key (trustedUnder).
		if stored.KMS() {
			if under, unshown := trustedUnder(enc, unkeyed, kerr, stored.KMSKeyID); !under {
				if err := t.refuseWritersKey(ctx, "its compaction", merged, src.Key, stored.KMSKeyID); err != nil {
					return manifest.StoredSSE{}, unshownBy(err, unshown)
				}
			}
		}
	}
	// The #2697 review, 4: the compaction's backup, and its checked copy,
	// are stored as the version's own manifest is (asRead), which an undo
	// stores back: not under a key only whoever stored it vouches for. Round
	// 3, 1: of the version the flag let through too, whose key the check
	// above judges only where the compaction is stored under it: where the
	// key of the data can't be shown, the compaction is stored with SSE-S3,
	// and the backup was stored under that manifest's key unchecked.
	// Round 3, 2: as the HEAD that found that manifest to back up reported
	// it stored (origSSE, compactionSource). A HEAD of it here, on every
	// trusted run, was a request the plan didn't make before, which a
	// role denied it, or a throttle, failed.
	//
	// Round 4, 2: origSSE whichever manifest the flag let through, which
	// the compaction checks the backup is stored as (sameStorage).
	asRead := origSSE
	if asRead.KMS() {
		enc, unkeyed, kerr := found()
		// Round 2, 2: a HEAD of the data that failed otherwise
		// (throttled, a 5xx, the run cancelled) shows nothing of its
		// keys, and dataUnder took it for no data seen, so the backup
		// was stored under that key unchecked. As above, it is the
		// run's error; data under more than one key is judged as there.
		var keys *manifest.CompactionKeysError
		if kerr != nil && !keyUnshown(kerr) && !errors.As(kerr, &keys) {
			return manifest.StoredSSE{}, fmt.Errorf("--trust-plaintext-manifest let the manifest of upload %s, %s, "+
				"through, and whether the backup of the version's manifest s3://%s/%s, stored as that manifest is, "+
				"under KMS key %s, would be under a key none of the compaction's data is under can't be told: %w",
				id, at, t.judge.bucket, origKey, asRead.KMSKeyID, kerr)
		}
		if under, unshown := trustedUnder(enc, unkeyed, kerr, asRead.KMSKeyID); !under {
			if err := t.refuseWritersKey(ctx, "the backup of its manifest", merged, origKey,
				asRead.KMSKeyID); err != nil {
				return manifest.StoredSSE{}, unshownBy(err, unshown)
			}
		}
	}
	return stored, nil
}

// errNoKeyShown is why nothing shows the key of the data a compaction names
// where CompactionKey found nothing to show it by: the chain's newest
// version is sealed, or no chain was judged (the #2697 review, round 5, 3).
var errNoKeyShown = errors.New("the chain's newest version is sealed, or no chain was judged, which shows no key of " +
	"its data")

// trustedUnder reports, on a run a trust flag let a version through
// (trustedSSE), whether what CompactionKey found of the data a compaction
// names, enc, unkeyed and kerr, shows key to be one of the data's (dataUnder),
// and when it can't, why: data stored over, or a HEAD S3 refused
// (keyUnshown; the #2697 review, round 3, 1), or nothing found to show it
// by, as for a sealed chain (errNoKeyShown; round 5, 3). Nothing then shows
// that key to be the data's, so only the operator vouches for it: dataUnder
// takes such an answer to show nothing, and the manifest a trusted
// compaction or its backup is stored as was under any KMS key unchecked.
// trustedSSE returns any other failure of CompactionKey's before it asks.
func trustedUnder(enc manifest.ObjectEncryption, unkeyed bool, kerr error, key string) (under bool, unshown error) {
	if keyUnshown(kerr) {
		return false, kerr
	}
	seen, under := dataUnder(enc, unkeyed, kerr, key)
	if !seen {
		return false, errNoKeyShown
	}
	return under, nil
}

// unshownBy returns err, refuseWritersKey's, with unshown, why the key of the
// compaction's data can't be shown (trustedUnder), when it is a
// *writersKeyError; err otherwise.
func unshownBy(err, unshown error) error {
	var w *writersKeyError
	if unshown != nil && errors.As(err, &w) {
		w.unshown = unshown
	}
	return err
}

// dataUnder reports what CompactionKey's answer, enc, unkeyed and err,
// shows of the data a compaction names (the #2697 review): seen, whether
// what it found shows which KMS keys that data is under, none included, as
// for data found outside KMS, or none found (round 2, 1); and under, whether
// key is one of them. A key that can't be shown, or a HEAD that failed,
// shows none, and so does a sealed chain.
func dataUnder(enc manifest.ObjectEncryption, unkeyed bool, err error, key string) (seen, under bool) {
	var keys *manifest.CompactionKeysError
	switch {
	case errors.As(err, &keys):
		return true, slices.ContainsFunc(keys.Keys, func(k string) bool { return manifest.SameStoredKey(k, key) })
	case err != nil:
		return false, false
	case enc.KMS():
		return true, manifest.SameStoredKey(enc.KMSKeyID, key)
	}
	return unkeyed, false
}

// trustedStoredSSE returns how trustedSSE stores a compaction whose trusted
// manifest is stored as sse, under a KMS key, by what CompactionKey found of
// its data, enc and err: with SSE-S3 when sse is under the key a read of the
// compaction judges it by, or that key can't be shown (keyUnshown), and as
// sse otherwise. err is returned when CompactionKey failed otherwise.
//
// The #2638 review, round 8, 1: where the chain's data is under more than one
// key (manifest.CompactionKeysError), a read of the compaction judges each
// object by the key the compaction is stored under, so stored under one of
// them it vouches for the data under it. The compaction of a chain with data
// under K1 and K2, whose flagged version's manifest is under K1, was stored
// under K1, and every read after served the files whose data is under K1 with
// no flag. It is stored with SSE-S3 when sse is under any of them. Round 8,
// 2: keys are compared by manifest.SameStoredKey, as CompactionKey compares
// them, so on a store that reports SSE-KMS with no key ID, a manifest under
// the key of its data is seen to be.
func trustedStoredSSE(sse manifest.StoredSSE, enc manifest.ObjectEncryption, err error) (manifest.StoredSSE, error) {
	sseS3 := manifest.StoredSSE{Algorithm: types.ServerSideEncryptionAes256}
	var keys *manifest.CompactionKeysError
	switch {
	case errors.As(err, &keys):
		if slices.ContainsFunc(keys.Keys, func(k string) bool { return manifest.SameStoredKey(k, sse.KMSKeyID) }) {
			return sseS3, nil
		}
		return sse, nil // no key a read of the compaction trusts it under
	case keyUnshown(err), err == nil && enc.KMS() && manifest.SameStoredKey(enc.KMSKeyID, sse.KMSKeyID):
		return sseS3, nil
	case err != nil:
		return manifest.StoredSSE{}, err
	}
	return sse, nil
}

// keyUnshown reports whether err, CompactionKey's, says the key of the data
// a read of the compaction judges it by can't be shown, where trustedSSE
// stores the compaction with SSE-S3 (the #2638 review, round 6, 2): that
// data stored over since its manifest (manifest.ErrDataStoredOver), or a
// HEAD of it that S3 refused. Any other failure is the run's, and returned.
func keyUnshown(err error) bool {
	return errors.Is(err, manifest.ErrDataStoredOver) || manifest.IsAccessDenied(err)
}

// trustUsed reports whether g let a refusal through on request on this run,
// by either flag (manifest.ManifestStorageGuard.TrustUsed): a chain a read
// refuses without it, whose compaction, and anything else prune stores over
// or from it, is stored as the manifest read was, so a later read without
// the flag refuses it too (the #2638 review, round 4).
func trustUsed(g *manifest.ManifestStorageGuard) bool {
	plaintext, keys := g.TrustUsed()
	return plaintext || keys
}

// storedSSE returns how prune stores merged, the compaction of the version g
// judged, and its backup (#2614): as the data object under a KMS key a read
// of the compaction judges it by is stored (ManifestStorageGuard.
// CompactionKey), its algorithm and Bucket Key setting with its key (#2614
// review), or, when none of its data is under a KMS key, as its manifest at
// origKey is stored, which whoever stored it could do, with SSE-S3 kept
// explicit (the #2638 review, round 6, 3); the zero StoredSSE, the bucket's
// default encryption, when S3 reports none for it. Where none of the data
// it names is under a KMS key, none of it found included, and that manifest
// is under a KMS key the operator doesn't vouch for, it is a
// *writersKeyError (refuseWritersKey; the #2697 review, and round 2, 1).
// The backup of the version's manifest, and its checked copy, are stored as
// that manifest is (origSSE, compactionSource), which an undo stores back:
// where the compaction is stored as its data is, a manifest under another KMS
// key the operator doesn't vouch for is a *writersKeyError too (round 4, 1).
// Not under the key the manifest's content records
// (applyManifestSSE), which whoever wrote the
// manifest chose: a planted version recorded the dataset's key, and its
// compaction was stored under it with the operator's credentials. A key that
// can't be shown is an error: data stored over, or a HEAD S3 refused, which
// CheckChain may let through.
//
// #2638 review: the newest version's key (DataKey) is not always the one a
// read of the compaction judges it by. A compaction that names no data of
// its own under a KMS key is judged by each object read, so one of a chain
// whose data is under more than one key can't be stored under any: that is
// an error too (manifest.ErrCompactionKeys), which names the way out.
func (t pruneTrust) storedSSE(ctx context.Context, g *manifest.ManifestStorageGuard, merged *manifest.Manifest,
	origKey string, origSSE manifest.StoredSSE, again bool) (manifest.StoredSSE, error) {
	object, enc, unkeyed, err := compactionKey(ctx, g, merged, again)
	switch {
	case errors.Is(err, manifest.ErrCompactionKeys):
		// #2865: the prune after it removes versions whose data is under a
		// key the full version doesn't show, which it refuses without
		// --trust-manifest-key naming the full version's key (#2657).
		return manifest.StoredSSE{}, fmt.Errorf("%w. Prune doesn't compact a version over a change of key that it "+
			"stored no data under: write a full version of the dataset (sync --force), which stores all of its data "+
			"under the key it is given and builds on no version, and prune again with --trust-manifest-key naming "+
			"that key's ARN or ID (none, for a full version stored outside KMS), which then removes the versions "+
			"before it and compacts none. Without the flag, that prune refuses too, as the versions it removes hold "+
			"data under a key the full version doesn't show (#2657); --kms-key-id vouches for none of it", err)
	case err != nil:
		return manifest.StoredSSE{}, fmt.Errorf("the KMS key its data is stored under can't be shown: %w", err)
	}
	key := origKey
	if object != "" {
		key = object
	}
	head, err := t.judge.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(t.judge.bucket), Key: aws.String(key)})
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("read how s3://%s/%s is stored: %w", t.judge.bucket, key, err)
	}
	sse := manifest.StoredSSEOf(head)
	if storedAgain(object, sse, enc) {
		return manifest.StoredSSE{}, fmt.Errorf("s3://%s/%s, whose key showed its data's, %s, isn't stored under it "+
			"now: it was stored again since", t.judge.bucket, key, enc.KMSKeyID)
	}
	// #2697 review: with none of the data it names under a KMS key
	// (unkeyed), a manifest object under one is under a key whoever stored
	// it chose, which may be anyone who may PutObject. The compaction, the
	// one manifest of the versions prune then deletes, and its backup, were
	// stored under it with the operator's credentials, and could be read
	// only while that key's owner let them. So that is refused, before
	// anything is stored, unless the key is the operator's. Round 2, 1: and
	// so where none of the data it names was found, as for a head planted to
	// tombstone every file, which was stored under its planter's key
	// unchecked. A sealed chain is stored as before.
	//
	// Round 9: the compaction is then stored as this HEAD found that
	// manifest stored (sse), and its backup as the HEAD before the plan
	// found it (origSSE), which the backup is checked against
	// (sameStorage): the key judged must be the key each is stored under.
	// The same bytes stored again under another key keep their ETag, so a
	// writer who stored the manifest under the operator's key for this HEAD
	// alone had the backup stored under its own, judged by no check.
	if object == "" && !sameStorage(sse, origSSE) {
		return manifest.StoredSSE{}, compactionChanged(merged.UploadID, fmt.Errorf("s3://%s/%s is stored %s now, and "+
			"was stored %s when prune read it to back it up, and the compaction and its backup are stored as it is",
			t.judge.bucket, key, storageOf(sse), storageOf(origSSE)))
	}
	if object == "" && unkeyed && sse.KMS() {
		if err := t.refuseWritersKey(ctx, "its compaction, and the backup of its manifest,", merged, key,
			sse.KMSKeyID); err != nil {
			return manifest.StoredSSE{}, err
		}
	}
	// #2752: and where the compaction is stored as its data is (object),
	// under the key of the newest version's own data, the chain's base
	// shows that key, or the operator vouches for it. A version planted
	// over the dataset with its own data and manifest under its planter's
	// key had the compaction and its backup stored under that key.
	if object != "" {
		if err := t.refuseUnbasedKey(ctx, g, merged, object, enc); err != nil {
			return manifest.StoredSSE{}, err
		}
	}
	// Round 4, 1: and where the compaction is stored as its data is
	// (object), the backup is stored as the version's manifest is, which a
	// head with no data of its own, planted under its planter's key over
	// data under the dataset's, had stored under the planter's key, its
	// checked copy too, and an undo stored back.
	if object != "" && origSSE.KMS() && !manifest.SameStoredKey(origSSE.KMSKeyID, enc.KMSKeyID) {
		if err := t.refuseWritersKey(ctx, "the backup of its manifest", merged, origKey,
			origSSE.KMSKeyID); err != nil {
			return manifest.StoredSSE{}, err
		}
	}
	// The #2638 review, round 6, 3: SSE-S3 asked for explicitly, as
	// manifestStoredAs keeps it. The zero StoredSSE stored the compaction of
	// a manifest stored with SSE-S3 as the bucket stores objects by default,
	// under that default's KMS key when it has one.
	if head.ServerSideEncryption == types.ServerSideEncryptionAes256 {
		sse.Algorithm = types.ServerSideEncryptionAes256
	}
	return sse, nil
}

// storedAgain reports whether object, the data object whose key, enc, shows
// how to store a compaction (CompactionKey), is now stored as sse, under
// another key or outside KMS: stored again since. "" is no such object.
// Keys are compared as the guard compares them: an ARN and the bare key ID
// it ends in are one key (the #2638 review, round 6, 4), and so are two a
// store reports with no key ID (manifest.SameStoredKey, round 8, 2), where
// encryption.SameKey refused every compaction a prune stores there.
func storedAgain(object string, sse manifest.StoredSSE, enc manifest.ObjectEncryption) bool {
	return object != "" && (!sse.KMS() || !manifest.SameStoredKey(sse.KMSKeyID, enc.KMSKeyID))
}

// manifestStoredAs returns how the manifest of upload id that prune read as
// src, at origKey, is stored, which an undo of its compaction stores it as
// again (#2638 review), with SSE-S3 asked for explicitly kept as such: stored
// under the bucket's default instead, it would be under that default's KMS
// key, when the bucket has one. A manifest stored again since the read is a
// change of the version (compactionChanged): the undo would store the
// manifest read as another one is stored.
func manifestStoredAs(ctx context.Context, s3Client *s3.Client, bucket, id, origKey string,
	src manifest.ManifestSource) (manifest.StoredSSE, error) {
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(origKey)})
	if err != nil {
		return manifest.StoredSSE{}, fmt.Errorf("compaction of %s: read how its manifest s3://%s/%s is stored: %w", id,
			bucket, origKey, err)
	}
	if origKey == src.Key && manifest.ETagGiven(src.ETag) && !manifest.SameETag(aws.ToString(head.ETag), src.ETag) {
		return manifest.StoredSSE{}, compactionChanged(id, fmt.Errorf("s3://%s/%s is not the object read", bucket,
			origKey))
	}
	sse := manifest.StoredSSEOf(head)
	if head.ServerSideEncryption == types.ServerSideEncryptionAes256 {
		sse.Algorithm = types.ServerSideEncryptionAes256
	}
	return sse, nil
}

// compactionFailed is the error of a prune of the dataset under prefix in
// bucket whose compaction of upload id failed (cause), stored the
// compactions of this run before it, in order. Nothing is deleted. The
// #2697 review, round 4, 3: a compaction judged again just before it is
// stored can be refused after those of other kept versions are stored, as
// a forked dataset has one per branch (#1019), and the error said only that
// nothing was deleted. Each stored stands: it is a valid, self-contained
// version, its backup beside it, and a prune again finds it compacted.
func compactionFailed(bucket, prefix, id string, stored []string, cause error) error {
	if len(stored) == 0 {
		return fmt.Errorf("compaction of %s failed — nothing deleted: %w", id, cause)
	}
	backups := make([]string, 0, len(stored))
	for _, s := range stored {
		backups = append(backups, "s3://"+bucket+"/"+manifest.UploadKey(prefix, s, manifest.ManifestFileNameGZ)+
			preCompactBackupSuffix)
	}
	stands := fmt.Sprintf("upload %s before it, and that compaction stands: it is a valid, self-contained version of "+
		"the same files, and its backup, %s, holds the manifest it replaced", stored[0], backups[0])
	if len(stored) > 1 {
		stands = fmt.Sprintf("uploads %s before it, and those compactions stand: each is a valid, self-contained "+
			"version of the same files, and their backups, %s, hold the manifests they replaced",
			strings.Join(stored, ", "), strings.Join(backups, ", "))
	}
	return fmt.Errorf("compaction of %s failed, and nothing is deleted. Prune compacted %s. Run prune again once "+
		"what stopped this one is fixed: it finds those versions compacted already, compacts %s, and deletes the "+
		"pruned versions' objects: %w", id, stands, id, cause)
}

// sameStorage reports whether a and b, how S3 reports two objects stored,
// store them alike: both outside KMS, or under one algorithm and KMS key
// (manifest.SameStoredKey).
func sameStorage(a, b manifest.StoredSSE) bool {
	if !a.KMS() || !b.KMS() {
		return a.KMS() == b.KMS()
	}
	return a.Algorithm == b.Algorithm && manifest.SameStoredKey(a.KMSKeyID, b.KMSKeyID)
}

// storageOf says how sse stores an object, as a refusal says it.
func storageOf(sse manifest.StoredSSE) string {
	if !sse.KMS() {
		return "outside KMS"
	}
	return fmt.Sprintf("with %s under KMS key %s", sse.Algorithm, sse.KMSKeyID)
}

// compactedWriteFailed is the error of the compaction of upload id, read
// at src, whose write of the compacted manifest failed with err, once its
// backup at bakKey was stored. When the write stored nothing, the backup
// goes too: a writer that can't read its manifests takes a backup's word
// that the version is compacted (throughCompaction), and a later prune
// refuses the version as another prune's. Nothing is stored when the
// manifest changed since prune read it (ErrManifestChanged). A store that
// doesn't support the write's condition (ErrConditionalWritesUnsupported,
// the #3146 review) can take If-None-Match on the backup copy and answer the
// compaction's If-Match 501, which unsupportedCompactedWrite judges.
func compactedWriteFailed(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, bakKey, id, run string,
	src manifest.ManifestSource, sent *manifest.SentObject, err error) error {
	switch {
	case errors.Is(err, manifest.ErrManifestChanged):
		removeCompactionBackup(ctx, warn, s3Client, bucket, bakKey)
		return compactionChanged(id, err)
	case errors.Is(err, manifest.ErrConditionalWritesUnsupported):
		return unsupportedCompactedWrite(ctx, s3Client, bucket, bakKey, id, run, src, sent, err)
	}
	return fmt.Errorf("write compacted manifest: %w", err)
}

// unsupportedCompactedWrite is the error of the compaction of upload id,
// read at src, whose write of the compacted manifest, sent, the store
// answered 501 (err). The 501 is the answer to the write's last attempt
// only (the #3146 review, round 2): an earlier one, whose answer was lost,
// may have stored the compaction, which the backup at bakKey then marks.
// Round 3: and one can still land after any read, so the backup is never
// removed here. A read of the version's manifest chooses only what the error
// says: where it is the compaction sent, the compaction is stored,
// unchecked (compactionUnchecked); otherwise compactedWriteState says what
// was read, and the advice to follow once no attempt can still land.
func unsupportedCompactedWrite(ctx context.Context, s3Client *s3.Client, bucket, bakKey, id, run string,
	src manifest.ManifestSource, sent *manifest.SentObject, err error) error {
	failed := fmt.Errorf("write compacted manifest: %w", err)
	ours, serr := sent.Stored(ctx, s3Client)
	if ours {
		return compactionUnchecked(id, run, bucket, bakKey, sent, fmt.Errorf("an earlier attempt of the compacted "+
			"manifest's write, whose answer was lost, stored it, and the store refused the next: %w", failed))
	}
	state, advice := compactedWriteState(ctx, s3Client, bucket, bakKey, id, run, src, sent, serr)
	return fmt.Errorf("upload %s may be compacted: the store refused the compacted manifest's conditional write, "+
		"but that answers only its last attempt, and an earlier one, whose answer was lost, may have stored it, or "+
		"may yet: the store can commit an attempt after it answers a later one. So the compaction's backup, "+
		"s3://%s/%s, is kept, and nothing is deleted. %s. Wait a few minutes, so that no attempt the store hasn't "+
		"answered can still land, and then follow this. %s. Then run prune again: %w", id, bucket, bakKey, state,
		advice, failed)
}

// compactedWriteState reads back the version's manifest, beside the backup
// at bakKey, of a compaction read at src whose write, sent, the store
// answered 501, and which isn't the compaction sent (serr, the error of
// that read). It returns what it found, and the advice that takes the
// backup from that state, by backupRule: where the version's manifest is
// gone, as another command removed the version meanwhile, seenGone, as
// compactionNotRestored and undoFailed say (the #3146 review, round 3); and
// otherwise seenUnknown, whose compaction may be this prune's, unchecked.
// Round 4: gone, or absent, is said only when both reads, sent.Stored's GET
// and the HEAD here, found nothing. A HEAD that finds nothing after a GET
// read another command's manifest said the version was gone, and to delete
// the backup: the reads disagree, and what is there is unknown.
func compactedWriteState(ctx context.Context, s3Client *s3.Client, bucket, bakKey, id, run string,
	src manifest.ManifestSource, sent *manifest.SentObject, serr error) (state, advice string) {
	key := strings.TrimSuffix(bakKey, preCompactBackupSuffix)
	keep := fmt.Sprintf("it may be this prune's compaction, and whether another command, such as balance, "+
		"rewrote a version it merges while prune ran can't be told. If one was, and the manifest is this "+
		"compaction (%s), store the backup there again: the version is then as it was before the compaction, and "+
		"the backup marks no compaction, so delete it. Otherwise %s", compactionCheck(bucket, key, id, run, sent),
		markCheckedAdvice(bucket, bakKey))
	rule := backupRule(bucket, key, bakKey, seenUnknown, keep)
	absent := fmt.Sprintf("Check that `aws s3api head-object --bucket %s --key %s` still answers Not Found",
		shellArg(bucket), shellArg(key))
	head, herr := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	headNone, getNone := manifest.IsNotFound(herr), manifest.IsNotFound(serr)
	switch {
	case headNone && getNone && src.Key == key:
		return fmt.Sprintf("Its manifest, s3://%s/%s, is gone: another command, such as delete, removed the version "+
				"while prune ran", bucket, key),
			fmt.Sprintf("%s. If it does: %s. If a manifest is there: %s", absent,
				backupRule(bucket, key, bakKey, seenGone, ""), rule)
	case headNone && getNone:
		return fmt.Sprintf("No object is at s3://%s/%s, where the compaction is stored, as none was when prune read "+
				"the version's manifest at s3://%s/%s", bucket, key, bucket, src.Key),
			fmt.Sprintf("%s. If it does, the compaction isn't stored, and the backup marks none: delete it (`aws "+
				"s3api delete-object --bucket %s --key %s`). If a manifest is there: %s", absent, shellArg(bucket),
				shellArg(bakKey), rule)
	case herr != nil && !headNone:
		return fmt.Sprintf("Reading s3://%s/%s again, to tell, failed: %v", bucket, key, herr), rule
	case serr != nil && !getNone:
		return fmt.Sprintf("Reading s3://%s/%s again, to tell whether it is the compaction, failed: %v", bucket, key,
			serr), rule
	case headNone:
		return fmt.Sprintf("Reading s3://%s/%s again, prune found an object there that isn't the compaction it sent, "+
			"and then none: another command, such as balance or delete, changed it meanwhile", bucket, key), rule
	case getNone:
		return fmt.Sprintf("Reading s3://%s/%s again, prune found no object there, and then one: another command, such "+
			"as balance, stored it meanwhile", bucket, key), rule
	case src.Key == key && manifest.SameETag(aws.ToString(head.ETag), src.ETag):
		return fmt.Sprintf("When prune read it again, s3://%s/%s was still the manifest it read (ETag %s)", bucket,
			key, src.ETag), rule
	}
	return fmt.Sprintf("s3://%s/%s is neither the manifest prune read nor the compaction it sent: another command, "+
		"such as balance, stored it", bucket, key), rule
}

// compactionChanged is the error of a compaction of upload id whose manifest
// another command changed after the compaction read it (#1853), cause saying
// how the compaction found that.
func compactionChanged(id string, cause error) error {
	return fmt.Errorf("its manifest changed while prune compacted upload %s (another command, such as balance, "+
		"rewrote it), so the compaction isn't stored, and the version's manifest is as that command left it; run "+
		"prune again to plan against the versions as they are now: %w", id, cause)
}

// undoIfAncestorChanged checks that each of ancestors, the versions the
// compaction of upload id merged, is still the manifest read (reads), now
// that the compacted manifest, sent, is stored at bucket and prefix (#1853).
// The write could only be conditional on id's own manifest: a balance of an
// ancestor in between deleted the chunks it vacated, which the compacted
// manifest names. Once the compacted manifest is stored, a balance that
// lists the manifests sees it, and keeps the chunks it names. What it finds
// decides (#1858 review round 2):
//
//   - An ancestor another command rewrote: the compaction is undone.
//     original, id's manifest as read, is stored again, on condition that the
//     compacted one is still there, and its backup at bakKey is removed.
//   - An ancestor another command removed, as a second prune does once it
//     finds the compaction: the compaction stands. It is the only manifest
//     that names what that version stored, and undoing it chained the
//     version to one that was gone. The error says whether every object
//     compacted, the manifest stored, names is stored.
//   - A check that failed, or both of the above: the compaction and its
//     backup are kept, and the error names the backup (compactionUnchecked).
//     Nothing is undone on evidence that tells nothing.
//
// Each way, the error says to run prune again, and prune deletes nothing.
//
// #1858 review round 3: checked, when not nil, records on the backup that the
// compaction is good, or stands. Once an undo is stored, the versions are
// checked again: a command that didn't see the backup (a prune of an earlier
// release) may have removed one meanwhile. Then the version builds on one
// that is gone, the error says so, and the backup is kept. #1858 review
// round 4: a check that fails, or an undo that does, doesn't record it: the
// backup may be the only manifest of the version as it was, and the error
// says to store it again, so another prune keeps the versions it builds on.
//
// #1905: the compaction is then the only manifest that names what the
// version removed stored, as when it stands. When every object it names is
// stored, it is stored again over the undo (compactAgain), the version
// restores, and the backup records that the compaction stands. Otherwise
// the error says why it isn't.
//
// sse is how the compaction is stored, which compactAgain stores it as
// again, and asRead how original was stored when prune read it, which the
// undo stores it as (#2638 review): the undo puts the version back as it
// was.
func undoIfAncestorChanged(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, prefix, bakKey, id, run string,
	ancestors []*manifest.Manifest, reads map[string]manifest.ManifestSource, sent *manifest.SentObject, original []byte,
	compacted *manifest.Manifest, checked func(), sse, asRead manifest.StoredSSE) error {
	if checked == nil {
		checked = func() {}
	}
	var rewritten, removed string
	var why, unknown error
	for _, a := range ancestors {
		src := reads[a.UploadID]
		head, err := headManifestAgain(ctx, s3Client, bucket, src.Key)
		switch {
		case err == nil && !manifest.ETagGiven(src.ETag):
			// #3150: nothing to check against, which compactVersion refuses
			// before anything is written (compactionUnguarded).
			unknown = errors.Join(unknown, fmt.Errorf("s3://%s/%s was read with no ETag", bucket, src.Key))
		case manifest.IsNotFound(err):
			if removed == "" {
				removed = a.UploadID
			}
		case err != nil:
			unknown = errors.Join(unknown, fmt.Errorf("check s3://%s/%s again: %w", bucket, src.Key, err))
		case !manifest.SameETag(aws.ToString(head.ETag), src.ETag):
			if rewritten == "" {
				rewritten, why = a.UploadID, fmt.Errorf("s3://%s/%s is not the object read", bucket, src.Key)
			}
		}
	}
	if unknown == nil && rewritten == "" {
		checked()
	}
	switch {
	case unknown != nil:
		return compactionUnchecked(id, run, bucket, bakKey, sent, unknown)
	case rewritten != "" && removed != "":
		return compactionUnchecked(id, run, bucket, bakKey, sent, fmt.Errorf("version %s was rewritten, and version %s removed, "+
			"while prune compacted it, so neither the compaction nor the chain it replaced is known to name only stored "+
			"objects", rewritten, removed))
	case removed != "":
		return compactionStands(ctx, s3Client, bucket, prefix, id, removed, compacted)
	case rewritten == "":
		return nil
	}
	var undo manifest.SentObject
	var other bool // another command's manifest is there
	undoErr := func() error {
		ours, ok, err := compactionThere(ctx, s3Client, sent)
		if err != nil {
			return err
		}
		if !ok {
			other = true
			return errors.New("another command rewrote the compacted manifest since")
		}
		m, err := manifest.FromJSON(original)
		if err != nil {
			return err
		}
		// #2062: the undo is the backup's bytes, so it is of the backup's size
		// (and of its ETag but under SSE-KMS), as a writer that can't read its
		// manifests holds a copy of the backup to (#2057). This release's
		// encoding of the manifest read can be another size: of one a later
		// release stored, with a field this one doesn't know. When nothing of
		// that write was sent, as the backup can't be read or isn't the
		// manifest read, the undo is that encoding, as before.
		// #2090: either is stored here, where prune read the manifest, as
		// the compaction is. A version copied or replicated here from
		// another bucket records that one, where UploadToS3 writes: the undo
		// was a plain write over the original's manifest there, and this
		// bucket kept the compaction. prune reads, compacts and deletes only
		// in this bucket. UploadObjectToS3 writes here, so m is as read, and
		// the backup, of the bytes prune read, is m's (#2096 review, L1).
		// #2655: and not as the backup's content records: anyone who may
		// PutObject may write that. The bytes stored are the manifest prune
		// read and judged (UploadObjectToS3 refuses others). #2638 review:
		// they are stored as that manifest was (asRead), not as the
		// compaction is (sse), under the key its data was found under: a
		// version whose manifest was stored outside KMS, which a read
		// refuses and --trust-plaintext-manifest let prune compact, read as
		// genuine with no flag once undone.
		storedUnder := manifest.StoredUnder(asRead)
		err = m.UploadObjectToS3(ctx, s3Client, bucket, bakKey, manifest.IfUnchanged(ours), manifest.RecordSent(&undo),
			storedUnder)
		if err != nil && undo.Key == "" {
			_, _ = fmt.Fprintf(warn, "Warning: the undo of the compaction of %s falls back to storing the re-encoding of "+
				"the manifest prune read, as this release encodes it, not the bytes of its backup s3://%s/%s (%v), so it "+
				"may be another size than the backup: while the backup is kept, a writer that can't read its manifests "+
				"may take it for the compaction\n", id, bucket, bakKey, err)
			m.Bucket = bucket
			err = m.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(ours), manifest.RecordSent(&undo), storedUnder)
		}
		other = errors.Is(err, manifest.ErrManifestChanged) && !manifest.IsNotFound(err)
		return err
	}()
	if undoErr != nil {
		return undoFailed(id, run, rewritten, bucket, bakKey, sent, why, undoErr, other)
	}
	undone := fmt.Sprintf("the manifest of version %s, which compacting upload %s merges, changed while prune compacted "+
		"it (another command, such as balance, stored another manifest of it), so the compaction is undone", rewritten, id)
	gone, unsure := ancestorsGone(ctx, s3Client, bucket, ancestors, reads)
	switch {
	case gone != "":
		lost := fmt.Sprintf("%s, but version %s, which upload %s builds on again, was removed meanwhile (another "+
			"command removed it, such as a prune of a release before v0.52.0, which doesn't read the backup a compaction "+
			"leaves)", undone, gone, id)
		// #1905: the compaction is the only manifest that names what that
		// version stored, as when it stands (compactionStands).
		stored, whyNot := compactAgain(ctx, s3Client, bucket, prefix, compacted, &undo, sse)
		if stored {
			checked()
			return fmt.Errorf("%s, so the compaction is stored again: every object it names is stored, and it is the "+
				"only manifest that names what version %s stored, so upload %s restores. Nothing is deleted, and prune "+
				"run again plans against the versions as they are now: %w", lost, gone, id, why)
		}
		return fmt.Errorf("%s, so a restore of upload %s can't get past version %s, and the compaction isn't stored "+
			"again: %s. Nothing is deleted. The manifest of upload %s from before the compaction is kept at s3://%s/%s: %w",
			lost, id, gone, whyNot, id, bucket, bakKey, why)
	case unsure != nil:
		return fmt.Errorf("%s, but whether each version upload %s builds on again is still stored can't be told (%v), so "+
			"the manifest of upload %s from before the compaction is kept at s3://%s/%s, and nothing is deleted; run "+
			"prune again to plan against the versions as they are now: %w", undone, id, unsure, id, bucket, bakKey, why)
	}
	removeCompactionBackup(ctx, warn, s3Client, bucket, bakKey)
	return fmt.Errorf("%s: upload %s builds on its versions as before, each of them still stored, and nothing is deleted; "+
		"run prune again to plan against the versions as they are now: %w", undone, id, why)
}

// compactionThere reads the compaction sent stored back, as its undo is on
// condition that it is still the manifest there (SentObject.Source), and
// reports whether it is. The #3184 review, round 1: the undo is on
// condition of an ETag this run holds. The read-back is of the compaction's
// bytes, so the object there is the one its write stored, whose ETag the
// write's response gave, which it takes when the read gave none: a store
// that gives none on a GET refused the undo, once the compaction stood.
func compactionThere(ctx context.Context, s3Client *s3.Client, sent *manifest.SentObject) (manifest.ManifestSource,
	bool, error) {
	ours, ok, err := sent.Source(ctx, s3Client)
	if ok && !manifest.ETagGiven(ours.ETag) {
		ours.ETag = sent.ETag
	}
	return ours, ok, err
}

// compactAgain stores compacted, the compaction of its upload, again over
// undo, the undo of it, once a version the undo builds on again is found
// removed (#1905), when every object compacted names is stored: then it
// restores, where the undo can't get past the version removed. The write is
// on condition that undo is still the object there, and as the compaction
// was first stored (sse, #2614 review), not as its content records. It
// reports whether it stored it, or why not.
func compactAgain(ctx context.Context, s3Client *s3.Client, bucket, prefix string, compacted *manifest.Manifest,
	undo *manifest.SentObject, sse manifest.StoredSSE) (bool, string) {
	if !manifest.ETagGiven(undo.ETag) {
		return false, "S3 gave no ETag for the undo, so a write over it can't be on condition that it is still there"
	}
	missing, err := keptObjectsMissing(ctx, s3Client, bucket, prefix, []*manifest.Manifest{compacted},
		[]*manifest.Manifest{compacted})
	switch {
	case err != nil:
		return false, fmt.Sprintf("whether every object it names is stored can't be told (%v)", err)
	case len(missing) > 0:
		return false, missing[0].String(bucket) + ", so a restore of it can't bring those files back either"
	}
	src := manifest.ManifestSource{Bucket: undo.Bucket, Key: undo.Key, ETag: undo.ETag}
	if err := compacted.UploadToS3(ctx, s3Client, true, manifest.IfUnchanged(src), manifest.StoredUnder(sse)); err != nil {
		return false, fmt.Sprintf("storing it again failed (%v)", err)
	}
	return true, ""
}

// ancestorsGone checks again, once an undo is stored, that the manifest of
// each of ancestors is still stored where it was read (reads), and returns
// the first that isn't, or the error of the checks that failed (#1858 review
// round 3).
func ancestorsGone(ctx context.Context, s3Client *s3.Client, bucket string, ancestors []*manifest.Manifest,
	reads map[string]manifest.ManifestSource) (gone string, unsure error) {
	for _, a := range ancestors {
		key := reads[a.UploadID].Key
		_, err := headManifestAgain(ctx, s3Client, bucket, key)
		switch {
		case manifest.IsNotFound(err):
			return a.UploadID, nil
		case err != nil:
			unsure = errors.Join(unsure, fmt.Errorf("check s3://%s/%s again: %w", bucket, key, err))
		}
	}
	return "", unsure
}

// headManifestAgain HEADs the manifest a read found at key again. One read
// at the legacy key ("<p>//uploads/…", #1012) that is gone from there and
// stored at the normalized key was moved there by a rewrite: balance stores
// its manifest at the normalized key and removes the legacy one (#1171), as
// a compaction does (#1858 review round 5). It returns that object's HEAD,
// whose ETag isn't the one read, so the version counts as rewritten, not
// removed: a balance of a legacy version a compaction merges deleted the
// chunks it vacated, and the compaction stood, naming them.
func headManifestAgain(ctx context.Context, s3Client *s3.Client, bucket, key string) (*s3.HeadObjectOutput, error) {
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	normalized := normalizedObjectKey(key)
	if !manifest.IsNotFound(err) || normalized == key {
		return head, err
	}
	moved, merr := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(normalized)})
	switch {
	case merr == nil:
		return moved, nil
	case manifest.IsNotFound(merr):
		return nil, err
	}
	return nil, fmt.Errorf("check s3://%s/%s, where a rewrite of it is stored: %w", bucket, normalized, merr)
}

// compactionStands is the error of a compaction of upload id that stands
// because version removed, which it merged, was removed meanwhile (#1858
// review round 2): it is the only manifest that names the objects that
// version stored. It says whether every object compacted names is stored:
// the command that removed the version may have deleted some.
func compactionStands(ctx context.Context, s3Client *s3.Client, bucket, prefix, id, removed string,
	compacted *manifest.Manifest) error {
	state := "every object it names is stored"
	missing, err := keptObjectsMissing(ctx, s3Client, bucket, prefix, []*manifest.Manifest{compacted}, []*manifest.Manifest{compacted})
	switch {
	case err != nil:
		state = fmt.Sprintf("whether every object it names is stored can't be told (%v)", err)
	case len(missing) > 0:
		state = missing[0].String(bucket) + ", which the command that removed that version may have deleted, so a " +
			"restore of upload " + id + " can't bring those files back"
	}
	return fmt.Errorf("the manifest of version %s, which compacting upload %s merges, was removed while prune "+
		"compacted it (another command, such as another prune, removed it), so the compaction stands: it is the only "+
		"manifest that names what that version stored, and %s; nothing is deleted, and prune run again plans "+
		"against the versions as they are now", removed, id, state)
}

// compactionNotRestored is the error of a compaction of upload id stored at
// key whose restore failed, once prune removed the version's legacy manifest
// (#1858 review rounds 6 and 7), cause saying how. The versions the
// compaction merges are unchecked, so the backup at bakKey is kept, as
// compactionUnchecked keeps it, but the error never says to store it at key
// again, as compactionUnchecked's does: another command's manifest may be
// there, and the backup may name objects that command deleted.
//
//   - ErrManifestChanged, the object there another: another command, such as
//     balance, stored a manifest over the compaction, which is kept.
//   - ErrManifestChanged, nothing there: another command, such as delete,
//     removed the version.
//   - Anything else: what is there can't be told.
func compactionNotRestored(id, bucket, key, bakKey string, cause error) error {
	if errors.Is(cause, manifest.ErrManifestChanged) && manifest.IsNotFound(cause) {
		return fmt.Errorf("upload %s is compacted, but its manifest s3://%s/%s was deleted while prune removed the copy "+
			"a release before v0.44.0 stored, so another command, such as delete, removed the version meanwhile, and "+
			"the compaction isn't stored again. Nothing is deleted. Prune keeps the backup s3://%s/%s, the version's "+
			"manifest from before the compaction, if that command left it; run prune again to plan against the versions "+
			"as they are now: %w", id, bucket, key, bucket, bakKey, cause)
	}
	state := fmt.Sprintf("another command, such as balance, stored a manifest of it at s3://%s/%s while prune removed "+
		"the copy a release before v0.44.0 stored, so that command's manifest is kept, not the compaction", bucket, key)
	if !errors.Is(cause, manifest.ErrManifestChanged) {
		state = fmt.Sprintf("storing the compaction again, once prune removed the copy a release before v0.44.0 stored, "+
			"failed, so what is at s3://%s/%s now can't be told: another command, such as balance, may have stored its "+
			"manifest there", bucket, key)
	}
	return fmt.Errorf("upload %s is compacted, but %s. Don't store the backup s3://%s/%s over it: the command may have "+
		"deleted objects the backup names. Whether a version the compaction merges changed meanwhile can't be told, so "+
		"the backup is kept, and nothing is deleted. Check the version with `cargoship verify %s --deep`. If it "+
		"passes: %s. Then run prune again: until then a prune keeps the versions the "+
		"backup builds on, and none deletes anything while a kept version names an object that isn't stored. If it "+
		"reports a file CORRUPTED or a chunk missing, keep the backup, and don't run `dataset prune` on the dataset or "+
		"`delete` the version until it is repaired: a balance of a release before v0.52.0 of a compacted version may "+
		"have stored another version's bytes as a file (https://github.com/scttfrdmn/cargoship/issues/1930); see "+
		"https://github.com/scttfrdmn/cargoship/issues/1940: %w", id, state, bucket, bakKey,
		shellArg("s3://"+bucket+"/"+strings.TrimSuffix(key, "/"+manifest.ManifestFileNameGZ)),
		backupRule(bucket, key, bakKey, seenUnknown, ""), cause)
}

// compactionUnchecked is the error of a compaction of upload id whose
// versions couldn't be checked again once it was stored, cause saying why
// (#1858 review round 2). Whether another command changed one meanwhile
// can't be told, so the compaction and its backup at bakKey are kept: one
// that did leaves a compacted manifest that may name objects it deleted, and
// the backup is the version as it was before. sent is the compaction's
// latest write.
//
// #1852 follow-up: storing the backup again is advised only once the
// manifest at the version's key is checked to be still the compaction
// (compactionCheck). Another command, such as a balance of the compaction,
// may have stored its own there since, which names what it stored, and the
// backup would replace it: round 7 fixed that for a failed restore
// (compactionNotRestored) only.
//
// The review of #2665, round 6, finding 1: once the compaction stands, the
// backup is kept, marked checked (markCheckedAdvice), not deleted, as it
// said: balance reads it to tell a compaction a release before v0.55.0
// stored. Only once it is stored over the compaction, which undoes it, is
// it deleted: the version's manifest is then a copy of it, which no prune
// compacts while it is there.
func compactionUnchecked(id, run, bucket, bakKey string, sent *manifest.SentObject, cause error) error {
	key := strings.TrimSuffix(bakKey, preCompactBackupSuffix)
	return fmt.Errorf("upload %s is compacted, but whether another command, such as balance, changed a version it "+
		"merges meanwhile can't be told, so the compaction and its backup s3://%s/%s are kept, and nothing is deleted. "+
		"If one was rewritten while prune ran, first check that the manifest at s3://%s/%s is still this compaction: "+
		"%s. Only then store that backup there again: another command, such as a balance of upload %s, may have "+
		"stored its manifest there since, and the backup would replace it. The version is then as it was before the "+
		"compaction: its manifest is a copy of the backup, which builds on the version before it, so the backup marks "+
		"no compaction: delete it, and run prune again. If none was rewritten, the compaction stands. %s. Then run "+
		"prune again. Until then a prune keeps the versions the backup builds on, and none deletes anything while a "+
		"kept version names an object that isn't stored: %w", id, bucket, bakKey, bucket, key,
		compactionCheck(bucket, key, id, run, sent), id, backupRule(bucket, key, bakKey, seenCompaction, ""), cause)
}

// compactionCheck says how to tell that the manifest at key is still the
// compaction sent stored: by the ETag S3 gave its write, or, when it gave
// none, by its SHA-256 (#1981 review, F5). LastModified tells nothing: a
// manifest another command, such as a balance of the compaction, stores
// over it is later too.
//
// The #3146 review, round 4: its commands are quoted for the platform's
// shell, as backupCheck's are, and the hash is two plain commands, a
// download and the platform's hash of the file (fileSHA256CommandFor), not a
// pipe to shasum, which Windows doesn't have.
//
// Round 5: the file was compaction-check.json.gz, for every check, and a
// download that failed (S3 refuses the GET, the key is gone, or the object
// is SSE-C) left a file an earlier check wrote, which the hash then read: a
// match had the user store the backup over another command's manifest. It
// is named by the upload, id, and this prune's run (compactionCheckFile),
// and the advice says to stop when the download fails, and to compare only
// a file this download wrote.
func compactionCheck(bucket, key, id, run string, sent *manifest.SentObject) string {
	if manifest.ETagGiven(sent.ETag) {
		return fmt.Sprintf("its ETag is %s (`aws s3api head-object --bucket %s --key %s`)", sent.ETag,
			shellArg(bucket), shellArg(key))
	}
	file := compactionCheckFile(id, run)
	return fmt.Sprintf("S3 gave no ETag for the compaction's write, so compare the manifest's SHA-256 with the "+
		"compaction's, %x, in any letter case: download it (`aws s3 cp %s %s`). If the download fails, stop: "+
		"the manifest isn't known to be the compaction, and a file of that name an earlier check left tells "+
		"nothing. Otherwise hash the file (`%s`): compare only a file this download wrote",
		sha256.Sum256(sent.Body), shellArg("s3://"+bucket+"/"+key), shellArg(file),
		fileSHA256CommandFor(runtime.GOOS, file))
}

// compactionCheckFile is the local file compactionCheck has the user
// download the manifest of upload id to, to hash it, named by the upload and
// by run, the prune run whose compaction it checks (compactionRunMetaKey),
// so no other check's file has its name.
func compactionCheckFile(id, run string) string {
	return "compaction-" + id + "-" + run + ".json.gz"
}

// fileSHA256CommandFor is the command that prints the SHA-256 of the file
// at path in the shell of the platform goos (a runtime.GOOS value): shasum
// on Unix, PowerShell's Get-FileHash on Windows, which has no shasum, and
// prints the hash in upper case.
func fileSHA256CommandFor(goos, path string) string {
	if goos == "windows" {
		return "Get-FileHash -Algorithm SHA256 " + shellarg.QuoteFor(goos, path)
	}
	return "shasum -a 256 " + shellarg.QuoteFor(goos, path)
}

// undoFailed is the error of a compaction of upload id that is undone, as
// version rewritten changed meanwhile (why), and whose undo failed (cause).
// The compaction, sent, and its backup at bakKey are kept. It used to say to
// store the backup at the version's key whatever is there (#1981 review,
// F2): when another command, such as a balance of the compaction, has
// stored its manifest there (other), that names what it stored and not the
// chunks it deleted, which the backup may name, so it says not to. So it
// does when the version's manifest is gone, as another command removed the
// version. Otherwise what is there can't be told, and it says to check that
// the compaction still is, first. A backup that isn't stored over the
// compaction is kept, marked checked, as compactionUnchecked says (#2665
// review, round 6).
func undoFailed(id, run, rewritten, bucket, bakKey string, sent *manifest.SentObject, why, cause error, other bool) error {
	key := strings.TrimSuffix(bakKey, preCompactBackupSuffix)
	failed := fmt.Sprintf("upload %s is compacted, but version %s, which the compaction merged, changed meanwhile "+
		"(another command, such as balance, rewrote its manifest; %v), so the compacted manifest may name objects "+
		"that command deleted, and undoing the compaction failed. Nothing is deleted.", id, rewritten, why)
	switch {
	case !other && manifest.IsNotFound(cause):
		return fmt.Errorf("%s The manifest s3://%s/%s is gone, as another command, such as delete, removed the "+
			"version meanwhile, so don't store the backup s3://%s/%s there: that command may have deleted objects it "+
			"names. %s. Then run prune again: until then a prune keeps the versions it builds on: %w", failed, bucket,
			key, bucket, bakKey, backupRule(bucket, key, bakKey, seenGone, ""), cause)
	case other:
		return fmt.Errorf("%s Another command, such as a balance of upload %s, has stored its manifest at s3://%s/%s "+
			"since, so don't store the backup s3://%s/%s over it: that command may have deleted objects the backup "+
			"names. Check the version with `cargoship verify %s --deep`. If it passes: %s. Then run prune "+
			"again: until then a prune keeps the versions it builds on. If it "+
			"reports a file CORRUPTED or a chunk missing, keep the backup, and don't run `dataset prune` on the "+
			"dataset or `delete` the version until it is repaired; see "+
			"https://github.com/scttfrdmn/cargoship/issues/1940: %w", failed, id, bucket, key, bucket, bakKey,
			shellArg("s3://"+bucket+"/"+strings.TrimSuffix(key, "/"+manifest.ManifestFileNameGZ)),
			backupRule(bucket, key, bakKey, seenUnknown, ""), cause)
	case errors.Is(cause, manifest.ErrConditionNotApplicable):
		// The #3184 review, round 1: the store gave no ETag for the
		// compaction, so the undo, on condition that it is still there,
		// isn't sent. It was a plain write.
		return fmt.Errorf("%s The undo's write can't be on condition that the compaction is still the manifest there, "+
			"as the store gave no ETag for it, so it isn't sent: the compaction stands at s3://%s/%s, and it may name "+
			"chunks that are gone. The version's manifest from before the compaction is kept at s3://%s/%s. First "+
			"check that the manifest at s3://%s/%s is still this compaction: %s. If it is, put the backup back: %s. "+
			"The version is then as it was before the compaction: its manifest is a copy of the backup, which builds on "+
			"the version before it, so the backup marks no compaction: delete it (`aws s3api delete-object --bucket %s "+
			"--key %s`), and run prune again: until then a prune keeps the versions it builds on: %w", failed, bucket,
			key, bucket, bakKey, bucket, key, compactionCheck(bucket, key, id, run, sent),
			putBackupBackCommand(bucket, bakKey, key), shellArg(bucket), shellArg(bakKey), cause)
	}
	return fmt.Errorf("%s First check that the manifest at s3://%s/%s is still this compaction: %s. Only then store "+
		"the backup s3://%s/%s there again: another command, such as a balance of upload %s, may have stored its "+
		"manifest there since, and the backup would replace it. The version is then as it was before the "+
		"compaction: its manifest is a copy of the backup, which builds on the version before it, so the backup "+
		"marks no compaction: delete it, and run prune again: until then a prune keeps the versions it builds on: %w",
		failed, bucket, key,
		compactionCheck(bucket, key, id, run, sent), bucket, bakKey, id, cause)
}

// refuseMissingKeptObjects returns the refusal of a prune whose kept
// versions, keep, as manifests lists them now, name a data object that isn't
// stored (keptObjectsMissing), or one that couldn't check, and nil when every
// one is stored (#1858 review round 2).
func refuseMissingKeptObjects(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keep, manifests []*manifest.Manifest) error {
	missing, err := keptObjectsMissing(ctx, client, bucket, prefix, keep, manifests)
	if err != nil {
		return fmt.Errorf("refusing to delete anything: whether every object the kept versions name is stored can't be "+
			"told, so nothing was deleted: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	var b strings.Builder
	for _, m := range missing {
		_, _ = fmt.Fprintf(&b, "\n  - %s.", m.String(bucket))
	}
	return fmt.Errorf("refusing to delete anything: %d kept version(s) name data objects that aren't stored, so nothing "+
		"was deleted:%s\nEach was stored when prune checked, before it compacted anything (#2438), so another "+
		"command deleted them while prune ran, such as a "+
		"balance of a version a compaction merged, or an interrupted delete. Run prune again once that command is done; "+
		"while one stays missing, a restore of that version can't bring those files back, and prune deletes nothing",
		len(missing), b.String())
}

// refuseUnstoredKeptObjects returns the refusal of a prune, before it writes
// anything, whose kept versions, keep, would name a data object that isn't
// stored once compacted (#2438), and nil when every one is stored. Each of
// compactIDs is read as compactVersion stores its compaction and a restore
// then reads it (plannedCompactions), and every other version as it is in
// all, the versions prune listed. Prune wrote the compaction first, and its
// check before the deletes (refuseMissingKeptObjects) then refused, saying
// another command had deleted those objects while prune ran: a version
// compacted to name objects that weren't stored was left, with the backup
// beside it to put back by hand. The error names the cause: objects the
// versions name as they are now, which were missing before prune changed
// anything, or keys the compaction would name that its versions don't
// read. known is what a LIST prune made already found, so a root it listed
// isn't listed again; nil lists every one. With a dry run's warn, a LIST
// that fails is a warning on it, not a refusal: the dry run says what it
// can, as it does of a pruned version's root it can't list.
func refuseUnstoredKeptObjects(ctx context.Context, warn io.Writer, client s3ListObjectsAPI, bucket, prefix, datasetID string,
	keep []*manifest.Manifest, compactIDs []string, all []*manifest.Manifest, known *objectListing) error {
	cantTell := func(err error) error {
		// The #2443 review, N6: a LIST only. Any other error fails a dry
		// run too.
		var failed *listingError
		if warn != nil && errors.As(err, &failed) {
			_, _ = fmt.Fprintf(warn, "Warning: couldn't tell whether every object the kept versions name is stored, "+
				"which prune checks before it changes anything, and refuses to prune while it can't: %v\n", err)
			return nil
		}
		return fmt.Errorf("refusing to prune: whether every object the kept versions name is stored can't be told, so "+
			"nothing was changed: %w", err)
	}
	would, err := plannedCompactions(ctx, all, compactIDs, bucket, prefix, datasetID)
	if err != nil {
		return err
	}
	if known == nil {
		known = newObjectListing()
	}
	missing, err := keptObjectsMissingIn(ctx, client, bucket, prefix, keep, would, known)
	if err != nil {
		return cantTell(err)
	}
	if len(missing) == 0 {
		return nil
	}
	// The cause: what the versions name as they are now, which the listing
	// above mostly holds.
	now, err := keptObjectsMissingIn(ctx, client, bucket, prefix, keep, all, known)
	if err != nil {
		return cantTell(err)
	}
	compacted := func(ms []keptMissing) string {
		var b strings.Builder
		for _, m := range ms {
			_, _ = fmt.Fprintf(&b, "\n  - compacted, %s.", m.String(bucket))
		}
		return b.String()
	}
	if len(now) > 0 {
		listed := func(ms []keptMissing) string {
			var b strings.Builder
			for _, m := range ms {
				_, _ = fmt.Fprintf(&b, "\n  - %s.", m.String(bucket))
			}
			return b.String()
		}
		// The #2443 review, N2: and the compaction's cause, when it
		// applies too, which the next run would refuse with once these are
		// stored. Round 3, N2: each cause with its own remedy, so the
		// compaction's follows the missing objects', as "once they are
		// stored", and stands on its own after an earlier compaction's.
		more := missingBeyond(missing, now)
		plannedToo := func(lead, still string) string {
			if len(more) == 0 {
				return ""
			}
			return fmt.Sprintf("\n%s %d kept version(s) would %s name data objects at keys that aren't stored:%s\n%s",
				lead, len(more), still, compacted(more), unnamableCompaction)
		}
		// The #2443 review round 2, N2: a compaction an earlier release
		// stored, of the kind this check now refuses to write.
		earlier, gone, at := earlierCompacted(ctx, client, bucket, prefix, now, known)
		if len(gone) == 0 {
			return fmt.Errorf("refusing to prune: %d kept version(s) name data objects at keys that aren't stored, so "+
				"nothing was changed:%s\n%s%s", len(earlier), listed(earlier),
				earlierCompactionCause(bucket, at, len(earlier)), plannedToo("Compacting", "also"))
		}
		also := plannedToo("Once they are stored, compacting", "still")
		if len(earlier) > 0 {
			also += fmt.Sprintf("\nThese keys aren't stored either:%s\n%s", listed(earlier),
				earlierCompactionCause(bucket, at, len(earlier)))
		}
		// The #2443 review, N1: prune had removed nothing, but a command
		// beside it may have, after prune listed the versions.
		return fmt.Errorf("refusing to prune: %d kept version(s) name data objects that aren't stored, so nothing was "+
			"changed:%s\nThey were missing before prune changed anything: a delete by hand, a lifecycle rule, a "+
			"delete or balance that didn't finish, or one still running beside prune may have removed them. If a "+
			"command such as a balance is still running, run prune again once it is done. While one stays missing, a "+
			"restore of that version can't bring those files back (`cargoship verify --deep` of it names them), and "+
			"prune changes nothing%s", len(gone), listed(gone), also)
	}
	return fmt.Errorf("refusing to prune: compacting %d kept version(s) would name data objects at keys that aren't "+
		"stored, so nothing was changed:%s\nThe versions read every object they name as they are now. %s",
		len(missing), compacted(missing), unnamableCompaction)
}

// earlierCompacted splits now, the objects the kept versions name as they
// are now that aren't stored, into those a compaction an earlier release
// stored names at keys its versions didn't read, earlier, and the rest,
// gone (the #2443 review round 2, N2). Such a compaction is stored, so
// there is nothing to plan for it, and the check finds its version naming
// objects that aren't stored, as one whose objects were deleted. Its key
// names a bucket: "P/B/P/uploads/…" under the prefix P, or "B/uploads/…"
// at a bucket root, as the compaction of a version copied from bucket B
// does, or of one a release before format 2.1 recorded at the root of a
// bucket named uploads, and the object is stored at the key without it,
// "P/uploads/…". at is that key of the first of earlier. A LIST that
// fails leaves every one in gone: the refusal stands, with the cause it
// can name.
func earlierCompacted(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, now []keptMissing,
	l *objectListing) (earlier, gone []keptMissing, at string) {
	without := map[string]string{}
	var candidates []string
	for _, m := range now {
		for _, k := range m.keys {
			if c, ok := keyWithoutBucket(prefix, k); ok {
				without[k] = c
				candidates = append(candidates, c)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, now, ""
	}
	if l == nil {
		l = newObjectListing()
	}
	found, err := l.find(ctx, client, bucket, prefix, candidates, nil)
	if err != nil {
		return nil, now, ""
	}
	for _, m := range now {
		e, g := keptMissing{id: m.id}, keptMissing{id: m.id}
		for _, k := range m.keys {
			if _, ok := found[without[k]]; ok && without[k] != "" {
				e.keys = append(e.keys, k)
				if at == "" {
					at = without[k]
				}
				continue
			}
			g.keys = append(g.keys, k)
		}
		if len(e.keys) > 0 {
			earlier = append(earlier, e)
		}
		if len(g.keys) > 0 {
			gone = append(gone, g)
		}
	}
	return earlier, gone, at
}

// keyWithoutBucket is key, under prefix, with the bucket it names taken
// out: "P/uploads/…" for "P/B/P/uploads/…", or "uploads/…" for
// "B/uploads/…" at a bucket root (earlierCompacted). ok is false for a key
// of any other shape.
func keyWithoutBucket(prefix, key string) (string, bool) {
	p := strings.Trim(prefix, "/")
	rest, root := key, "uploads/"
	if p != "" {
		var ok bool
		if rest, ok = strings.CutPrefix(key, p+"/"); !ok {
			return "", false
		}
		root = p + "/uploads/"
	}
	_, tail, ok := strings.Cut(rest, "/")
	if !ok || !strings.HasPrefix(tail, root) {
		return "", false
	}
	return tail, true
}

// earlierCompactionCause says that the kept versions' objects
// earlierCompacted found are named by a compaction an earlier release
// stored, the first of them stored at at in bucket, in n versions. The
// backup it names may have been moved, as the upgrading notes for #1853
// advise (the #2443 review round 3, N1).
func earlierCompactionCause(bucket, at string, n int) string {
	the, it, of, keep := "the version", "it", "copy it over manifest.json.gz, run `cargoship verify --deep` of the "+
		"version, and move the backup elsewhere rather than delete it: the manifest is then a copy of it, which "+
		"builds on the version before it, so beside it the backup marks no compaction, and no prune compacts the "+
		"version while it is there", "Keep the version: prune can't compact it"
	if n > 1 {
		the, it, of, keep = "each version", "each", "copy each over that version's manifest.json.gz, run `cargoship "+
			"verify --deep` of each version, and move the backups elsewhere rather than delete them: each manifest is "+
			"then a copy of its backup, which builds on the version before it, so beside it the backup marks no "+
			"compaction, and no prune compacts the version while it is there", "Keep these versions: prune can't compact them"
	}
	return fmt.Sprintf("Each of these keys names a bucket, as a key of a version copied from another bucket does, or "+
		"one a release before format 2.1 recorded at a bucket root, and the object is stored at the key without it "+
		"(s3://%s/%s): a compaction a prune before v0.54.0 stored names them, where its versions read them without it "+
		"(https://github.com/scttfrdmn/cargoship/issues/2438). While `cargoship dataset versions` lists every version "+
		"%s builds on, the backup that prune left beside %s, manifest.json.gz.pre-compact.bak (or the copy of it you "+
		"moved elsewhere), reads them: %s. %s", bucket, at, it, the, of, keep)
}

// unnamableCompaction is why a compaction names objects at keys that aren't
// stored when the versions it merges read them (refuseUnstoredKeptObjects).
const unnamableCompaction = "A compacted manifest records one bucket, prefix and format for all of its entries, and " +
	"these entries' keys name other objects under them than under the version that recorded each, as a key that names " +
	"the bucket a version was copied from does, or one a release before format 2.1 recorded at a bucket root. Keep " +
	"these versions: prune can't compact them (https://github.com/scttfrdmn/cargoship/issues/2438)"

// missingBeyond is would, the objects the kept versions would name once
// compacted that aren't stored, less those of now, what they name as they
// are now that aren't: the objects only the compactions name.
func missingBeyond(would, now []keptMissing) []keptMissing {
	known := map[string]bool{}
	for _, m := range now {
		for _, k := range m.keys {
			known[k] = true
		}
	}
	var out []keptMissing
	for _, m := range would {
		keys := slices.DeleteFunc(slices.Clone(m.keys), func(k string) bool { return known[k] })
		if len(keys) > 0 {
			out = append(out, keptMissing{id: m.id, keys: keys})
		}
	}
	return out
}

// listingError is a LIST keptObjectsMissingIn made that failed, which a dry
// run's check before prune writes anything warns of rather than fails on
// (the #2443 review, N6).
type listingError struct{ err error }

// Error is the LIST's error.
func (e *listingError) Error() string { return e.err.Error() }

// Unwrap is the LIST's error.
func (e *listingError) Unwrap() error { return e.err }

// plannedCompactions is all, the versions prune listed, with each of
// compactIDs that builds on another version replaced by its compaction as
// compactVersion stores it, in bucket under prefix, and a restore then reads
// it (#2438): the merged view of its chain made a compaction (asCompaction),
// then encoded and decoded, which drops what only a merge knows of each
// entry, such as the prefix and bucket of the version that recorded it
// (#2151) or the release that wrote a chunk. One compactVersion refuses
// (unrecordableCompaction) is refused here, before anything is written.
func plannedCompactions(ctx context.Context, all []*manifest.Manifest, compactIDs []string, bucket, prefix,
	datasetID string) ([]*manifest.Manifest, error) {
	fetch := inMemoryFetch(all)
	compacted := make(map[string]*manifest.Manifest, len(compactIDs))
	for _, id := range compactIDs {
		target, err := fetch(ctx, id)
		if err == nil && target.PreviousManifestID == "" {
			continue // it builds on no version, and isn't compacted
		}
		if err == nil {
			compacted[id], err = plannedCompaction(ctx, fetch, target, bucket, prefix, datasetID)
		}
		if err != nil {
			// As the compaction itself fails, before it writes anything.
			return nil, fmt.Errorf("compaction of %s failed — nothing deleted: %w", id, err)
		}
	}
	out := make([]*manifest.Manifest, 0, len(all))
	for _, m := range all {
		if c, ok := compacted[m.UploadID]; ok {
			m = c
		}
		out = append(out, m)
	}
	return out, nil
}

// plannedCompaction is the compaction of target, a version that builds on
// another, as plannedCompactions reads it, its chain read through fetch.
func plannedCompaction(ctx context.Context, fetch manifest.ChainFetcher, target *manifest.Manifest, bucket, prefix,
	datasetID string) (*manifest.Manifest, error) {
	id := target.UploadID
	chain, err := manifest.ResolveChain(ctx, target, fetch)
	if err != nil {
		return nil, fmt.Errorf("resolve chain of %s: %w", id, err)
	}
	merged := manifest.MergeView(chain) // as compactVersion writes it
	if err := unrecordableCompaction(merged, id); err != nil {
		return nil, err
	}
	asCompaction(merged, chain, time.Time{}, bucket, prefix, id, datasetID) // what it names, not its time
	data, err := merged.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("encode the compaction of %s: %w", id, err)
	}
	c, err := manifest.FromJSON(data)
	if err != nil {
		return nil, fmt.Errorf("decode the compaction of %s: %w", id, err)
	}
	return c, nil
}

// maxMissingNamed is how many of a version's missing objects an error names.
const maxMissingNamed = 5

// keptMissing is a version, by its upload ID, that names data objects that
// aren't stored, and their keys.
type keptMissing struct {
	id   string
	keys []string
}

// String says which objects of m's version aren't stored in bucket, the
// first maxMissingNamed of them.
func (m keptMissing) String(bucket string) string {
	named := make([]string, 0, min(len(m.keys), maxMissingNamed))
	for _, k := range m.keys[:min(len(m.keys), maxMissingNamed)] {
		named = append(named, "s3://"+bucket+"/"+k)
	}
	more := ""
	if len(m.keys) > maxMissingNamed {
		more = fmt.Sprintf(" and %d more", len(m.keys)-maxMissingNamed)
	}
	return fmt.Sprintf("version %s names %d data object(s) that aren't stored: %s%s", m.id, len(m.keys),
		strings.Join(named, ", "), more)
}

// keptObjectsMissing returns each of keep, the versions a prune keeps, read as
// manifests lists them now and resolved through them, whose effective view
// names a data object that isn't stored under bucket, at its key or at any
// other key a restore reads it from (#1858 review round 2). The objects are
// found as delete finds them (existingObjects): one LIST of each upload root
// they are under, a request per 1,000 objects.
//
// #1858 review round 4: an object's legacy slashed key
// ("<prefix>//uploads/<id>/…", #1012) is looked for only when the object isn't
// found at the others, with one more LIST of each legacy upload root such an
// object is under. A release before v0.44.0, given the prefix with a trailing
// slash, stored a version's objects there, and nothing else did. Round 3
// listed it only for a version whose manifest records the prefix that way,
// and the compaction of such a version records it normalized, so its objects
// were missing, and every prune of the dataset was refused.
//
// A balance of a version a compaction merges, between its backup and its
// write, deletes chunks the compacted manifest names. A second prune that
// ran then trusted the compaction, and removed the versions the undo of it
// would chain the kept version to again: every file was lost. Nothing is
// deleted while a kept version names an object that isn't stored.
func keptObjectsMissing(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keep, manifests []*manifest.Manifest) ([]keptMissing, error) {
	return keptObjectsMissingIn(ctx, client, bucket, prefix, keep, manifests, newObjectListing())
}

// objectListing is what LISTs of upload roots found: each root listed in
// full (existingObjects lists the root of a key in one, uploadRootOf), and
// every object found under them.
type objectListing struct {
	roots   map[string]bool
	objects existingSet
}

// newObjectListing is a listing of nothing.
func newObjectListing() *objectListing {
	return &objectListing{roots: map[string]bool{}, objects: existingSet{}}
}

// listingOf is what existingObjects listed for keys under prefix: the root of
// each key that is in an upload root, which it listed in full, and listed,
// every object it found there.
func listingOf(prefix string, keys []string, listed existingSet) *objectListing {
	l := newObjectListing()
	for _, k := range keys {
		if root, ok := uploadRootOf(prefix, k); ok {
			l.roots[root] = true
		}
	}
	maps.Copy(l.objects, listed)
	return l
}

// find is which of keys exist in bucket, as existingObjects finds them: one
// in an upload root l has listed is looked up in l, and the rest are listed,
// and added to l (#2438: a prune's checks of its kept versions' objects
// list a root once for both).
func (l *objectListing) find(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keys []string,
	priors map[string][]string) (existingSet, error) {
	found := existingSet{}
	var rest []string
	for _, k := range keys {
		if root, ok := uploadRootOf(prefix, k); ok && l.roots[root] {
			if size, ok := l.objects[k]; ok {
				found[k] = size
			}
			continue
		}
		rest = append(rest, k)
	}
	if len(rest) == 0 {
		return found, nil
	}
	got, listed, err := existingObjects(ctx, client, bucket, prefix, rest, priors)
	if err != nil {
		return nil, err
	}
	maps.Copy(found, got)
	maps.Copy(l.objects, listed)
	for _, k := range rest {
		if root, ok := uploadRootOf(prefix, k); ok {
			l.roots[root] = true
		}
	}
	return found, nil
}

// keptObjectsMissingIn is keptObjectsMissing with the objects found in the
// upload roots l lists, which then holds the roots it listed too.
func keptObjectsMissingIn(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keep, manifests []*manifest.Manifest,
	l *objectListing) ([]keptMissing, error) {
	fetch := inMemoryFetch(manifests)
	type named struct {
		id, key string
		alts    []string // the other keys a restore reads it from, but its legacy one
		legacy  string   // its legacy slashed key, or ""
	}
	var objects []named
	var keys []string
	priors := map[string][]string{} // each alternate, so one outside an upload root is found in its chunks' root
	for _, k := range keep {
		m, err := fetch(ctx, k.UploadID)
		if err != nil {
			return nil, fmt.Errorf("read kept version %s: %w", k.UploadID, err)
		}
		eff, err := manifest.ResolveEffective(ctx, m, fetch)
		if err != nil {
			return nil, fmt.Errorf("resolve the effective view of kept version %s: %w", k.UploadID, err)
		}
		at := manifest.NewObjectKeys(eff, eff.Prefix)
		for _, key := range manifest.OwnObjectKeys(eff, eff.Prefix) {
			o := named{id: k.UploadID, key: key}
			legacy, hasLegacy := manifest.LegacySlashedKey(eff.Prefix, key)
			for _, alt := range at.Alternates(key) {
				if hasLegacy && alt == legacy {
					o.legacy = legacy
					continue
				}
				o.alts = append(o.alts, alt)
			}
			objects = append(objects, o)
			keys = append(keys, key)
			for _, alt := range o.alts {
				keys = append(keys, alt)
				priors[alt] = nil
			}
		}
	}
	found, err := l.find(ctx, client, bucket, prefix, keys, priors)
	if err != nil {
		return nil, &listingError{err: err}
	}
	stored := func(o named) bool {
		for _, k := range append([]string{o.key, o.legacy}, o.alts...) {
			if _, ok := found[k]; ok && k != "" {
				return true
			}
		}
		return false
	}
	var legacy []string
	legacyPriors := map[string][]string{}
	for _, o := range objects {
		if o.legacy != "" && !stored(o) {
			legacy = append(legacy, o.legacy)
			legacyPriors[o.legacy] = nil
		}
	}
	if len(legacy) > 0 {
		atLegacy, err := l.find(ctx, client, bucket, prefix, legacy, legacyPriors)
		if err != nil {
			return nil, &listingError{err: err} // the #2443 review round 2, N1
		}
		maps.Copy(found, atLegacy)
	}
	var missing []keptMissing
	at := map[string]int{}
	for _, o := range objects {
		if stored(o) {
			continue
		}
		i, ok := at[o.id]
		if !ok {
			i = len(missing)
			at[o.id] = i
			missing = append(missing, keptMissing{id: o.id})
		}
		if !slices.Contains(missing[i].keys, o.key) {
			missing[i].keys = append(missing[i].keys, o.key)
		}
	}
	return missing, nil
}

// removeCompactionBackup removes the backup at bakKey of a compaction that
// isn't stored, or is undone (#1853), and says so on warn when it can't. It
// is the compaction's own: one is stored only where there is none (#1905,
// storeCompactionBackup).
func removeCompactionBackup(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, bakKey string) {
	if _, err := s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(bakKey)}); err != nil {
		_, _ = fmt.Fprintf(warn, "Warning: couldn't remove s3://%s/%s, the backup of a compaction that isn't stored: "+
			"%v. Delete it: a writer that can't read its manifests takes it to mean the version is compacted\n",
			bucket, bakKey, err)
	}
}

// pruneUnreadableError is dataset prune's refusal when manifests under the
// prefix, unreadable, can't be read (#919): any of them could be a member,
// or a kept version, of the dataset. #3071: each ID is as termsafe.LineFor
// writes it to stderr, which shows it, as are those of the errors below.
func pruneUnreadableError(unreadable []unreadableManifest) error {
	return fmt.Errorf("refusing to prune: %d upload manifest(s) under this prefix could not be read, so the dataset's "+
		"versions can't be determined safely (%s)", len(unreadable), unreadableSummaryFor(termsafe.Stderr(), unreadable))
}

// unreadableDuringPruneError is relistUnchanged's error when manifests,
// unreadable, became unreadable during the prune, before step.
func unreadableDuringPruneError(unreadable []unreadableManifest, step string) error {
	return fmt.Errorf("a manifest became unreadable during prune (%s); aborting before %s",
		unreadableSummaryFor(termsafe.Stderr(), unreadable), step)
}

// listDatasetsUnreadableError is dataset list's refusal when manifests,
// unreadable, can't be read (#1428): any of them could be a dataset's newest
// version, or a dataset of its own.
func listDatasetsUnreadableError(unreadable []unreadableManifest) error {
	return fmt.Errorf("refusing to list datasets: %d upload manifest(s) under this prefix could not be read, "+
		"and any of them could be a dataset's newest version (%s); fix access and retry",
		len(unreadable), unreadableSummaryFor(termsafe.Stderr(), unreadable))
}

// warnVersionsUnreadable says on w, stderr, that manifests, unreadable,
// couldn't be read, so any of them could be a version dataset versions
// doesn't list (#1428), each ID as termsafe.LineFor writes it to w (#3071).
// It says nothing when there are none.
func warnVersionsUnreadable(w io.Writer, unreadable []unreadableManifest) {
	if len(unreadable) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️  WARNING: %d upload manifest(s) under this prefix could not be read, "+
		"so any of them could be a version missing below: %s\n", len(unreadable), unreadableSummaryFor(w, unreadable))
}

// relistUnchanged re-lists the manifests under prefix and returns them, with
// where each was read from, or an error if one became unreadable or dataset
// datasetID's versions are no longer exactly those in before, the listing the
// prune plan was made from. step names what the check guards, for the error.
func relistUnchanged(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, datasetID string,
	before []*manifest.Manifest, step string) ([]*manifest.Manifest, map[string]manifest.ManifestSource, error) {
	after, unreadable, sources, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("re-list before %s: %w", step, err)
	}
	if len(unreadable) > 0 {
		return nil, nil, unreadableDuringPruneError(unreadable, step)
	}
	if datasetMembers(ctx, after, datasetID) != datasetMembers(ctx, before, datasetID) {
		return nil, nil, fmt.Errorf("the dataset changed during prune (a new version appeared, or one was removed); aborting before %s; re-run prune to plan against the current versions", step)
	}
	return after, sources, nil
}

// interruptedRefusal returns why a prune of plan must not go ahead for the
// interrupted uploads under prefix, or nil (#1714). An interrupted upload has
// a partial manifest only, so the versions prune lists leave it out, yet its
// partial manifest records its parent, and resume finishes the upload on it:
// a prune that removed the version it builds on left the resume a parent that
// was gone, as delete did before #1625. all are the final manifests under
// prefix, and deletionKeys the objects the prune deletes.
//
// A partial manifest that can't be read, or records another upload ID
// (readPartialManifests), could be one that does, so it refuses the prune as
// an unreadable final manifest does (#919).
//
// #3139: it returns the partial manifests it read too, which the check after
// the deletes judges again only once they have changed (removal.checked).
func interruptedRefusal(ctx context.Context, s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix string,
	plan *manifest.PrunePlan, all []*manifest.Manifest, deletionKeys []string) ([]*manifest.Manifest, error) {
	_, ids, err := listUploadIDs(ctx, s3Client, bucket, prefix)
	if err != nil {
		return nil, fmt.Errorf("unable to list the interrupted uploads under this prefix, so nothing was changed: %w", err)
	}
	partials, unreadable := readPartialManifests(ctx, s3Client, kmsClient, bucket, prefix, ids)
	if len(unreadable) > 0 {
		return partials, unreadablePartialsRefusal(bucket, prefix, unreadable)
	}
	stranded := strandedInterrupted(plan, all, partials, prefix, deletionKeys)
	if len(stranded) == 0 {
		return partials, nil
	}
	var b strings.Builder
	for _, s := range stranded {
		_, _ = fmt.Fprintf(&b, "\n  - %s %s. Resume it on the machine that ran it (`cargoship resume %s`, or its upload "+
			"command again with --resume), or delete it (`cargoship delete %s`).", s.id, s.why, shellArg(s.id),
			shellArg(uploadURL(bucket, prefix, s.id)))
	}
	return partials, fmt.Errorf("refusing to prune: %d interrupted upload(s), with a partial manifest only, need what this prune "+
		"removes, and a resume would then record a version that can't be restored:%s\nResume or delete each one, then "+
		"run prune again", len(stranded), b.String())
}

// strandedUpload is an interrupted upload a prune would strand, and why.
type strandedUpload struct{ id, why string }

// strandedInterrupted returns the uploads among partials, interrupted ones,
// that a prune of plan strands: one whose chain, followed through all and
// partials, reaches a pruned version before a kept one, and one that names an
// object in deletionKeys. A chain that reaches a kept version first is
// whole, since that version is kept and rewritten self-contained when its
// parent is pruned.
func strandedInterrupted(plan *manifest.PrunePlan, all, partials []*manifest.Manifest, prefix string,
	deletionKeys []string) []strandedUpload {
	kept := make(map[string]bool, len(plan.Keep))
	for _, m := range plan.Keep {
		kept[m.UploadID] = true
	}
	pruned := make(map[string]*manifest.Manifest, len(plan.Prune))
	for _, m := range plan.Prune {
		pruned[m.UploadID] = m
	}
	byID := make(map[string]*manifest.Manifest, len(all)+len(partials))
	for _, m := range slices.Concat(all, partials) {
		byID[m.UploadID] = m
	}
	refs := manifest.ReferencingUploads(deletionKeys, partials, prefix, "")
	var out []strandedUpload
	for _, p := range partials {
		if on := prunedAncestor(p, kept, pruned, byID); on != nil {
			out = append(out, strandedUpload{p.UploadID, "builds on " + versionLabels([]*manifest.Manifest{on}) +
				", which this prune removes"})
		} else if slices.Contains(refs, p.UploadID) {
			out = append(out, strandedUpload{p.UploadID, "names objects this prune deletes"})
		}
	}
	return out
}

// prunedAncestor returns the pruned version m's chain reaches before any kept
// one, or nil. The walk ends at a kept version, an ancestor not in byID, or a
// cycle.
func prunedAncestor(m *manifest.Manifest, kept map[string]bool, pruned, byID map[string]*manifest.Manifest) *manifest.Manifest {
	visited := map[string]bool{m.UploadID: true}
	for cur := m.PreviousManifestID; cur != "" && !visited[cur]; {
		if p, ok := pruned[cur]; ok {
			return p
		}
		if kept[cur] {
			return nil
		}
		visited[cur] = true
		parent, ok := byID[cur]
		if !ok {
			return nil
		}
		cur = parent.PreviousManifestID
	}
	return nil
}

// datasetMembers returns the sorted, comma-joined upload IDs of dataset
// datasetID's versions among all, for comparing two listings.
func datasetMembers(ctx context.Context, all []*manifest.Manifest, datasetID string) string {
	var ids []string
	for _, m := range readMembers(ctx, all, inMemoryFetch(all), datasetID) {
		ids = append(ids, m.UploadID)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// versionLabels renders a compact "vN(uploadID)" list for reporting.
func versionLabels(ms []*manifest.Manifest) string {
	parts := make([]string, len(ms))
	for i, m := range ms {
		parts[i] = fmt.Sprintf("v%d(%s)", m.VersionOrdinal, m.UploadID)
	}
	return strings.Join(parts, ", ")
}

// resolveDatasetVersion lists the manifests under bucket/prefix and returns the
// version of dataset datasetID that version or asOf selects, or its newest
// (selectDatasetVersion). It is how restore and browse resolve --dataset-id.
//
// #1428: the listing used to skip a manifest it couldn't read (corrupt, a KMS
// denial, a 5xx after retries), so with the newest version's manifest
// unreadable, restore --dataset-id restored an older version and exited 0.
// Any unreadable manifest under the prefix could be this dataset's newest
// version, or the one made by a date, as sync already treats it (#992). See
// checkUnreadableSelection for what is refused and what is warned about on w.
func resolveDatasetVersion(ctx context.Context, w io.Writer, s3Client *s3.Client, kmsClient *kms.Client,
	bucket, prefix, datasetID string, version int, asOf time.Time) (*manifest.Manifest, error) {
	all, unreadable, err := listUploadManifestsChecked(ctx, s3Client, kmsClient, bucket, prefix)
	if err != nil {
		return nil, err
	}
	sel, err := selectDatasetVersion(ctx, all, inMemoryFetch(all), datasetID, version, asOf)
	return checkUnreadableSelection(w, unreadable, datasetID, version > 0, "with --version", sel, err)
}

// checkUnreadableSelection applies #1428's rule to sel (or selErr), a version
// of dataset datasetID chosen from a listing with these unreadable manifests.
// When a manifest can't be read, the newest version, and the newest by a date,
// can't be known, so those selections are refused, naming the unreadable
// manifests, and saying how to name a version instead (naming: "with
// --version" for restore and browse). A version named (by its number, or in
// dataset diff its upload ID) that could be read is still that version: it
// goes ahead, with a warning on w. A named version that wasn't found may be
// one of the unreadable manifests, and says so.
func checkUnreadableSelection(w io.Writer, unreadable []unreadableManifest, datasetID string, named bool, naming string,
	sel *manifest.Manifest, selErr error) (*manifest.Manifest, error) {
	if len(unreadable) == 0 {
		return sel, selErr
	}
	// #3071: each ID as termsafe.LineFor writes it to w, in the warning, and
	// to stderr, which shows them, in an error.
	summary := unreadableSummaryFor(termsafe.Stderr(), unreadable)
	switch {
	case named && selErr == nil:
		_, _ = fmt.Fprintf(w, "⚠️  WARNING: %d upload manifest(s) under this prefix could not be read: %s\n"+
			"   Using dataset %s's version %d (upload %s), as named. Any of them could be a newer version of it.\n",
			len(unreadable), unreadableSummaryFor(w, unreadable), datasetID, sel.VersionOrdinal,
			termsafe.LineFor(w, sel.UploadID))
		return sel, nil
	case named:
		return nil, fmt.Errorf("%w; %d upload manifest(s) under this prefix could not be read, and it may be one of them (%s)",
			selErr, len(unreadable), summary)
	}
	return nil, fmt.Errorf("refusing to pick a version of dataset %s: %d upload manifest(s) under this prefix could not be read, "+
		"and any of them could be its newest version (%s); fix access and retry, or name a version that can be read %s",
		datasetID, len(unreadable), summary, naming)
}

// selectDatasetVersion picks the manifest for a version selector within `all`
// (filtered to datasetID): version > 0 → the exact VersionOrdinal; a non-zero
// asOf → the newest version created at or before it; otherwise HEAD (highest
// ordinal, then most recent). Shared by `dataset diff` and version-aware restore.
func selectDatasetVersion(ctx context.Context, all []*manifest.Manifest, fetch manifest.ChainFetcher, datasetID string, version int, asOf time.Time) (*manifest.Manifest, error) {
	members := readMembers(ctx, all, fetch, datasetID)
	if len(members) == 0 {
		return nil, fmt.Errorf("no dataset %q found under this prefix", datasetID)
	}
	switch {
	case version > 0:
		return selectOrdinal(members, datasetID, version)
	case !asOf.IsZero():
		return selectAsOf(members, datasetID, asOf)
	default:
		return datasetHead(members), nil
	}
}

// readDatasetOf is the dataset a read takes m for (selectDatasetVersion):
// manifest.DatasetIDOf, through fetch, or m's own upload ID when that can't
// be told, as for a legacy manifest whose chain root is gone.
func readDatasetOf(ctx context.Context, m *manifest.Manifest, fetch manifest.ChainFetcher) string {
	id, err := manifest.DatasetIDOf(ctx, m, fetch)
	if err != nil {
		return m.UploadID
	}
	return id
}

// readMembers is the versions of dataset datasetID among all, as a read
// narrows a listing to a dataset before it picks a version
// (selectDatasetVersion): each that readDatasetOf, through fetch, takes for it.
func readMembers(ctx context.Context, all []*manifest.Manifest, fetch manifest.ChainFetcher,
	datasetID string) []*manifest.Manifest {
	var members []*manifest.Manifest
	for _, m := range all {
		if readDatasetOf(ctx, m, fetch) == datasetID {
			members = append(members, m)
		}
	}
	return members
}

// readCountedTime is the time a read by date of dataset datasetID
// (`restore --as-of`, `browse --as-of`, `dataset diff` with a date) counts
// upload id from, over all, the manifests a listing holds: as
// resolveDatasetVersion counts it, over the dataset's members among all
// (readMembers, with all as the fetch), by manifest.EffectiveTimes
// (selectAsOf). A link of id's line that isn't a member, as another
// dataset's version or a legacy one whose root is gone, counts for nothing.
// Zero when id isn't a member, as when all doesn't hold it: a read of the
// dataset counts nothing from it. Over the dataset of the full version, it is
// the time that version, in place of id, records as not_before (#3053, the
// #3089 review, round 7).
func readCountedTime(ctx context.Context, all []*manifest.Manifest, id, datasetID string) time.Time {
	members := readMembers(ctx, all, inMemoryFetch(all), datasetID)
	i := slices.IndexFunc(members, func(m *manifest.Manifest) bool { return m.UploadID == id })
	if i < 0 {
		return time.Time{}
	}
	return manifest.EffectiveTimes(members)(members[i])
}

// datasetHead is a dataset's HEAD: its highest version, then the most recent.
func datasetHead(members []*manifest.Manifest) *manifest.Manifest {
	best := members[0]
	for _, m := range members[1:] {
		if m.VersionOrdinal > best.VersionOrdinal ||
			(m.VersionOrdinal == best.VersionOrdinal && m.CreatedAt.After(best.CreatedAt)) {
			best = m
		}
	}
	return best
}

// selectAsOf picks the version of a dataset that was its newest at asOf
// (#1640). A version counts from its effective time: the newest CreatedAt of
// it and its ancestors. A writer's clock that stepped back (#1453) can record
// a version as older than the one it builds on, and picking by its own
// CreatedAt returned a version holding changes made after asOf. A
// compaction has no ancestors, and counts from the newest CreatedAt of the
// versions it merged, which it records (manifest.NewestCreatedAt, #2706):
// once a prune compacted such a version, its own CreatedAt took it again. A
// full version (sync --force, a fleet cycle's after its cache expired) has no
// ancestors either, and counts from no earlier than the version it records
// it replaced (ReplacesManifestID, #2886): by its own CreatedAt alone, a
// writer whose clock was behind (a NAS with a dead RTC) made it, and every
// version built on it, the version of a date before the one it replaced. A
// version counts from only the versions it continues, and only those members
// hold (#2906 review round 1): a writer on a lagging branch numbers a version
// after its parent whenever it writes it, so the versions numbered below a
// version may include one written after it, on another branch. So a full
// version that records no version it replaced (one of a forked dataset, or
// written before v0.52.0) counts from its own time, as in v0.55.0. The cost:
// a version recorded with a clock ahead dates every version that continues
// it, a full version that records it replaced included. #3005: and once a
// prune removed the version a kept version continues, the kept one counts
// from the time it records the prune found it counted from (its compaction's
// NewestCreatedAt, or its NotBefore), not from its own clock. In a forked
// dataset the version on HEAD's line wins, as selectOrdinal picks (#1454,
// #1621): another branch's version is taken only when no version on HEAD's
// line is old enough, as for versions that record no parent at all.
func selectAsOf(members []*manifest.Manifest, datasetID string, asOf time.Time) (*manifest.Manifest, error) {
	byID := make(map[string]*manifest.Manifest, len(members))
	for _, m := range members {
		byID[m.UploadID] = m
	}
	// #3005: the rule dataset prune dates the versions it keeps by, so a
	// version it compacts or stamps counts from the same time after it.
	effective := manifest.EffectiveTimes(members)
	onLine := headLine(members, byID)
	// newer reports whether m, at its effective time at, is a later version
	// than best: by time, then, for versions of one time, by version number.
	newer := func(m *manifest.Manifest, at time.Time, best *manifest.Manifest, bestAt time.Time) bool {
		return best == nil || at.After(bestAt) || at.Equal(bestAt) && m.VersionOrdinal > best.VersionOrdinal
	}
	var best, line *manifest.Manifest
	var bestAt, lineAt time.Time
	for _, m := range members {
		at := effective(m)
		if at.After(asOf) {
			continue
		}
		if newer(m, at, best, bestAt) {
			best, bestAt = m, at
		}
		if onLine[m.UploadID] && newer(m, at, line, lineAt) {
			line, lineAt = m, at
		}
	}
	switch {
	case line != nil:
		return line, nil
	case best != nil:
		return best, nil
	}
	return nil, fmt.Errorf("dataset %q has no version at or before %s", datasetID, asOf.Format("2006-01-02"))
}

// headLine returns the upload IDs of a dataset's HEAD (datasetHead) and of
// each version among members it continues (manifest.ContinuesID), back to
// the first it can't reach. #3007: it walked parents only, while selectAsOf
// dates a version through the version a full version replaced too (#2886),
// so in a fork whose HEAD line crosses a full version, the branch that full
// version continues was off the line: --as-of took the other branch's
// version, and --version N refused a number both branches hold.
func headLine(members []*manifest.Manifest, byID map[string]*manifest.Manifest) map[string]bool {
	onLine := map[string]bool{}
	for cur := datasetHead(members); cur != nil && !onLine[cur.UploadID]; cur = byID[manifest.ContinuesID(cur)] {
		onLine[cur.UploadID] = true
	}
	return onLine
}

// selectOrdinal picks version n of a dataset. In a forked dataset (two syncs
// built on one version) a version number can name more than one version, and
// the first one listed used to win, possibly on a branch nothing continued
// (#1454). Now the one HEAD descends from wins (headLine, which crosses a full
// version to the version it records it replaced, #3007), and when none does
// (its own was pruned), the selection is refused with every candidate named.
func selectOrdinal(members []*manifest.Manifest, datasetID string, n int) (*manifest.Manifest, error) {
	var cands []*manifest.Manifest
	for _, m := range members {
		if m.VersionOrdinal == n {
			cands = append(cands, m)
		}
	}
	switch len(cands) {
	case 0:
		return nil, fmt.Errorf("dataset %q has no version %d", datasetID, n)
	case 1:
		return cands[0], nil
	}
	byID := make(map[string]*manifest.Manifest, len(members))
	for _, m := range members {
		byID[m.UploadID] = m
	}
	head := datasetHead(members)
	onLine := headLine(members, byID)
	for _, c := range cands {
		if onLine[c.UploadID] {
			return c, nil
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].CreatedAt.Before(cands[j].CreatedAt) })
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = fmt.Sprintf("%s (created %s)", c.UploadID, c.CreatedAt.UTC().Format(time.RFC3339))
	}
	return nil, fmt.Errorf("dataset %q forked, and version %d names %d versions, none of them an ancestor of HEAD (v%d, upload %s): %s. "+
		"Name the one you want by its upload: restore and browse take s3://BUCKET/PREFIX/uploads/UPLOAD_ID, and dataset diff takes the upload ID",
		datasetID, n, len(cands), head.VersionOrdinal, head.UploadID, strings.Join(ids, ", "))
}

func newDatasetDiffCmd() *cobra.Command {
	var region, datasetID, fromSel, toSel string
	var asJSON bool
	var trustKeys manifestKeys // #2300
	cmd := &cobra.Command{
		Use:   "diff S3_URL --dataset-id ID --from V --to V",
		Short: "Compare two versions of a dataset (added/removed/modified files)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			if datasetID == "" {
				return fmt.Errorf("%w: --dataset-id is required (see 'cargoship dataset list')", ErrUsage)
			}
			if fromSel == "" {
				return fmt.Errorf("%w: --from is required (a version number like 2, a date YYYY-MM-DD, or an upload ID)", ErrUsage)
			}
			bucket, prefix, err := parseS3URL(args[0])
			if err != nil {
				return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1309
			}
			for _, f := range [][2]string{{"--from", fromSel}, {"--to", toSel}} { // #2319: before the listing
				if err := checkSelector(f[1]); err != nil {
					return fmt.Errorf("%s: %w", f[0], err)
				}
			}
			s3Client, kmsClient, err := datasetClients(ctx, region, bucket)
			if err != nil {
				return err
			}
			// #1428: a manifest that can't be read could be the version a
			// selector means (checkUnreadableSelection).
			all, unreadable, sources, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
			if err != nil {
				return err
			}
			warnDatasetKeys(ctx, s3Client, cmd.ErrOrStderr(), all, sources, datasetID, trustKeys) // #2300
			fetch := inMemoryFetch(all)
			resolve := func(sel string) (*manifest.Manifest, error) {
				m, err := resolveSelector(ctx, all, fetch, datasetID, sel, time.Local)
				// #2392: an upload ID names one version, as a number does, so
				// an unreadable manifest of another upload doesn't stop it.
				id, byID := selectorUploadID(sel)
				if byID && err != nil && len(unreadable) > 0 {
					// #2392 review: an unreadable manifest's upload ID is
					// its key's, so one that names none of them, and none
					// that was read, is a mistyped selector still: exit 2.
					i := slices.IndexFunc(unreadable, func(u unreadableManifest) bool { return u.UploadID == id })
					if i < 0 {
						return nil, err // read, and in another dataset; or no upload at all
					}
					return nil, fmt.Errorf("upload %s's manifest could not be read (%v); fix access and retry",
						id, unreadable[i].Err)
				}
				return checkUnreadableSelection(cmd.ErrOrStderr(), unreadable, datasetID, byID || selectorOrdinal(sel) > 0,
					"by its number or its upload ID", m, err)
			}

			fromM, err := resolve(fromSel)
			if err != nil {
				return fmt.Errorf("--from: %w", err)
			}
			toM, err := resolve(toSel) // toSel "" → HEAD
			if err != nil {
				return fmt.Errorf("--to: %w", err)
			}

			fromEff, err := manifest.ResolveEffective(ctx, fromM, fetch)
			if err != nil {
				return fmt.Errorf("resolve --from effective view: %w", err)
			}
			toEff, err := manifest.ResolveEffective(ctx, toM, fetch)
			if err != nil {
				return fmt.Errorf("resolve --to effective view: %w", err)
			}
			d := manifest.DiffFiles(fromEff.Files, toEff.Files)

			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
					"dataset_id": datasetID,
					"from":       fromM.UploadID, "from_version": fromM.VersionOrdinal,
					"to": toM.UploadID, "to_version": toM.VersionOrdinal,
					"added": d.Added, "removed": d.Removed, "modified": d.Modified, "unchanged": d.Unchanged,
					"modified_unverified": d.Unverified, // #2887: of modified, those no checksum compares
				})
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Dataset %s: v%d → v%d\n", datasetID, fromM.VersionOrdinal, toM.VersionOrdinal)
			unverified := ""
			if n := len(d.Unverified); n > 0 {
				unverified = fmt.Sprintf(" (%d unverified)", n)
			}
			_, _ = fmt.Fprintf(out, "  +%d added  -%d removed  ~%d modified%s  =%d unchanged\n",
				len(d.Added), len(d.Removed), len(d.Modified), unverified, d.Unchanged)
			// #2879: each path on its row, on a terminal.
			for _, p := range d.Added {
				_, _ = fmt.Fprintf(out, "  + %s\n", termsafe.LineFor(out, p))
			}
			for _, p := range d.Removed {
				_, _ = fmt.Fprintf(out, "  - %s\n", termsafe.LineFor(out, p))
			}
			// #2887: stored again at the same size, where a version records
			// no checksum, so its bytes may be the same.
			unverifiedPaths := make(map[string]bool, len(d.Unverified))
			for _, p := range d.Unverified {
				unverifiedPaths[p] = true
			}
			for _, p := range d.Modified {
				note := ""
				if unverifiedPaths[p] {
					note = " (unverified: stored again at the same size, and a version records no checksum to compare)"
				}
				_, _ = fmt.Fprintf(out, "  ~ %s%s\n", termsafe.LineFor(out, p), note)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "Dataset ID (from 'cargoship dataset list')")
	cmd.Flags().StringVar(&fromSel, "from", "", "Baseline version: a number (v2 → 2), a date (YYYY-MM-DD, local time: the last version made by the end of that day), or an upload ID")
	cmd.Flags().StringVar(&toSel, "to", "", "Target version: a number, a date (local time) or an upload ID; default HEAD (latest)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	addTrustManifestKeyFlag(cmd, &trustKeys)
	return cmd
}

// resolveSelector parses a CLI version selector — "" (HEAD), an ordinal like "2"
// or "v2", a date "YYYY-MM-DD" (the end of that day in loc), or an upload ID of
// the dataset — and resolves it to a manifest via selectDatasetVersion.
func resolveSelector(ctx context.Context, all []*manifest.Manifest, fetch manifest.ChainFetcher, datasetID, sel string, loc *time.Location) (*manifest.Manifest, error) {
	if err := checkSelector(sel); err != nil {
		return nil, err
	}
	sel = strings.TrimSpace(sel)
	if sel == "" || strings.EqualFold(sel, "head") {
		return selectDatasetVersion(ctx, all, fetch, datasetID, 0, time.Time{})
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(sel, "v")); err == nil {
		return selectDatasetVersion(ctx, all, fetch, datasetID, n, time.Time{})
	}
	// #1433: a date is a whole day in loc, as restore --as-of reads it
	// (parseAsOf, #1043); read as a UTC day, it missed or took a version made
	// near midnight away from UTC.
	if _, err := time.Parse("2006-01-02", sel); err == nil {
		asOf, err := parseAsOf(sel, loc)
		if err != nil {
			return nil, err
		}
		return selectDatasetVersion(ctx, all, fetch, datasetID, 0, asOf)
	}
	// #1454: an upload ID names one version, even where a fork gives a
	// version number two.
	for _, m := range all {
		if m.UploadID != sel {
			continue
		}
		id, err := manifest.DatasetIDOf(ctx, m, fetch)
		if err != nil {
			id = m.UploadID // as selectDatasetVersion groups it
		}
		if id != datasetID {
			return nil, fmt.Errorf("upload %s is in dataset %s, not %s", sel, id, datasetID)
		}
		return m, nil
	}
	// #2319: a usage error, exit 2, as one checkSelector refuses is.
	return nil, fmt.Errorf("%w: invalid version selector %q (use a number like 2, v2, a date YYYY-MM-DD, or an upload ID of the dataset)",
		ErrUsage, sel)
}

// checkSelector refuses, as a usage error, a version selector that can't name
// a version whatever the listing holds (#2319): a version number below 1, a
// date that isn't one (2026-13-45, 2026-1-5), or a string with a path in it,
// which no upload ID holds. Each was taken for an upload ID, so dataset diff
// listed every manifest under the prefix, found none by that ID, and exited 1.
// A number below 1 (-1, and since the #2319 review 0, v0 and -0) was taken
// for HEAD.
func checkSelector(sel string) error {
	sel = strings.TrimSpace(sel)
	if sel == "" || strings.EqualFold(sel, "head") {
		return nil
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(sel, "v")); err == nil {
		if n < 1 {
			return fmt.Errorf("%w: version %q: a version number is 1 or more (or head, the newest)", ErrUsage, sel)
		}
		return nil
	}
	if dateShaped(sel) {
		if _, err := time.Parse("2006-01-02", sel); err != nil {
			return fmt.Errorf("%w: %q is not a date: use YYYY-MM-DD (%w)", ErrUsage, sel, err)
		}
		return nil
	}
	if strings.ContainsAny(sel, `/\`) || strings.Contains(sel, "..") {
		return fmt.Errorf("%w: invalid version selector %q: an upload ID holds no path (use a number like 2, v2, "+
			"a date YYYY-MM-DD, or an upload ID of the dataset)", ErrUsage, sel)
	}
	return nil
}

// dateShaped reports whether s is digits in the shape of a date, YYYY-M-D to
// YYYY-MM-DD, which no upload ID is.
func dateShaped(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) != 3 || len(parts[0]) != 4 {
		return false
	}
	for i, p := range parts {
		if p == "" || (i > 0 && len(p) > 2) || strings.Trim(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

// selectorOrdinal returns the version ordinal a selector names, as
// resolveSelector reads it, or 0 for HEAD, a date, or no valid selector.
func selectorOrdinal(sel string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(sel), "v"))
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// selectorUploadID returns the upload ID a selector names, as resolveSelector
// reads it: one that is not HEAD, a number or a date.
func selectorUploadID(sel string) (string, bool) {
	sel = strings.TrimSpace(sel)
	if sel == "" || strings.EqualFold(sel, "head") {
		return "", false
	}
	if _, err := strconv.Atoi(strings.TrimPrefix(sel, "v")); err == nil {
		return "", false
	}
	if _, err := time.Parse("2006-01-02", sel); err == nil {
		return "", false
	}
	return sel, true
}

// datasetClients loads S3 + KMS clients for bucket, in the region the --region
// flag, the SDK chain or the bucket gives (#986).
func datasetClients(ctx context.Context, region, bucket string) (*s3.Client, *kms.Client, error) {
	cfg, err := loadAWSConfig(ctx, region, bucket)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	s3Client := newS3Client(cfg)
	return s3Client, newKMSClient(cfg, s3Client, bucket), nil
}

// inMemoryFetch returns a ChainFetcher backed by the already-enumerated
// manifests, so DatasetIDOf/chain resolution needs no extra network calls.
func inMemoryFetch(all []*manifest.Manifest) manifest.ChainFetcher {
	byID := make(map[string]*manifest.Manifest, len(all))
	for _, m := range all {
		byID[m.UploadID] = m
	}
	return func(_ context.Context, id string) (*manifest.Manifest, error) {
		if m, ok := byID[id]; ok {
			return m, nil
		}
		return nil, fmt.Errorf("manifest %s not found under this prefix", id)
	}
}

// warnDatasetKeys warns on w of the versions in all, of dataset datasetID or
// of every dataset when it is "", whose encrypted manifests aren't sealed
// under the key of the version they build on (#2300), as list warns of one
// upload's chain. sources holds the manifest object each was read from, and
// trusted is --trust-manifest-key's keys. The dataset commands read no data,
// so they judge no more than that, and each plaintext version over an
// encrypted one against its key, through s3c (manifest.CheckListedManifestKeys,
// #2421 review 2); a restore of a version selected by --dataset-id judges its
// chain as it reads.
func warnDatasetKeys(ctx context.Context, s3c manifest.S3ObjectReader, w io.Writer, all []*manifest.Manifest,
	sources map[string]manifest.ManifestSource, datasetID string, trusted []string) {
	members := all
	if datasetID != "" {
		members = nil
		fetch := inMemoryFetch(all)
		for _, m := range all {
			id, err := manifest.DatasetIDOf(ctx, m, fetch)
			if err != nil {
				id = m.UploadID
			}
			if id == datasetID {
				members = append(members, m)
			}
		}
	}
	notes, err := manifest.CheckListedManifestKeys(ctx, s3c, members, sources, trusted)
	warnManifestKeys(w, notes, err)
}

// refuseQualifiedCompaction is the refusal of a prune whose compactions,
// compactIDs, merge a version whose keys name the bucket it was copied from
// (keyNamingRecordedBucket), read through fetch from bucket, or nil when
// none does (#2154). A version copied here from another bucket is pruned
// here, and its compaction records this bucket (#2090), so such a key, as an
// uploader before v0.16.0 recorded each chunk's, would resolve to an object
// that isn't stored: prune wrote the compaction, and the check before its
// deletes then refused, saying another command had deleted those objects. A
// prune that compacts no such version, such as one with nothing to prune,
// isn't refused (the #2437 review, N1).
func refuseQualifiedCompaction(ctx context.Context, compactIDs []string, fetch manifest.ChainFetcher, bucket string) error {
	for _, id := range compactIDs {
		target, err := fetch(ctx, id)
		if err != nil {
			return fmt.Errorf("load compaction target %s: %w", id, err)
		}
		if target.PreviousManifestID == "" {
			continue // it isn't compacted (compactVersion)
		}
		chain, err := manifest.ResolveChain(ctx, target, fetch)
		if err != nil {
			return fmt.Errorf("resolve chain of %s: %w", id, err)
		}
		for _, m := range chain {
			if key := keyNamingRecordedBucket(m, bucket); key != "" {
				return fmt.Errorf("prune does not yet support a copy whose keys name the bucket it was copied from: compacting version %s "+
					"merges version %s, which records bucket %q, and its key %q names it, but the dataset was read from bucket %q, where "+
					"the compaction would name objects that aren't stored, so nothing was changed (restore and verify read it from here; "+
					"keep the dataset unpruned here or, if its versions are the ones stored in bucket %q, prune it there)",
					id, m.UploadID, m.Bucket, key, bucket, m.Bucket)
			}
		}
	}
	return nil
}

// keyNamingRecordedBucket is a key of m, read from bucket, that names the
// bucket m records instead, or "" when there is none (#2154): a key that
// resolves to another object under bucket than under m's own
// (manifest.ResolveObjectKey), such as the bucket-qualified path or
// path-style URL an uploader before v0.16.0 recorded each chunk's key as. A
// manifest that records bucket, or no bucket, names none, and so does one
// whose keys are relative to its prefix, as every release since v0.16.0
// records them: those resolve to one object under either bucket.
func keyNamingRecordedBucket(m *manifest.Manifest, bucket string) string {
	if m.Bucket == "" || m.Bucket == bucket {
		return ""
	}
	names := func(key string) bool {
		return key != "" && manifest.ResolveObjectKey(m.Prefix, m.Bucket, key) != manifest.ResolveObjectKey(m.Prefix, bucket, key)
	}
	for _, c := range m.Chunks {
		if names(c.S3Key) {
			return c.S3Key
		}
	}
	for _, f := range m.Files {
		if names(f.S3Key) {
			return f.S3Key
		}
	}
	for _, s := range m.Shards {
		for _, key := range s.ChunkKeys {
			if names(key) {
				return key
			}
		}
	}
	return ""
}

// manifestSealed reports whether m is a version with an encrypted manifest:
// its content records manifest encryption, or it was read from an encrypted
// manifest object (sources, by upload ID). CargoShip seals only a manifest
// whose content records it (#163), so one that doesn't was sealed by someone
// else, and prune and `dataset versions` go by the read as well (#2452).
func manifestSealed(m *manifest.Manifest, sources map[string]manifest.ManifestSource) bool {
	return (m.Encryption != nil && m.Encryption.ManifestEncrypted) || sources[m.UploadID].Encrypted
}

// refuseForgedPruneVersion is prune's refusal of datasetID when a version of
// encrypted, of the manifests all, was read from its encrypted manifest
// object (sources) but records no manifest encryption, which CargoShip never
// seals (refuseUnclaimedSeal): the writers' tampering message, of the first
// such version, with the rest counted (#2463). It was refused as a genuine
// encrypted-manifest dataset (encryptedPruneRefusal), whose remedy ends by
// deleting the versions, so a forged one could be deleted unnoticed. nil when
// none is. It wraps manifest.ErrManifestDowngrade.
func refuseForgedPruneVersion(datasetID string, all []*manifest.Manifest, encrypted []string,
	sources map[string]manifest.ManifestSource) error {
	var versions []*manifest.Manifest
	for _, m := range all {
		if slices.Contains(encrypted, m.UploadID) {
			versions = append(versions, m)
		}
	}
	var forged []string
	var first *unclaimedSealError
	for _, m := range versions {
		var seal *unclaimedSealError
		if errors.As(refuseUnclaimedSeal([]*manifest.Manifest{m}, sources, chainRole{}), &seal) {
			forged = append(forged, m.UploadID)
			if first == nil {
				first = seal
			}
		}
	}
	if first == nil {
		return nil
	}
	more, them := "", "it"
	if n := len(forged) - 1; n > 0 {
		more, them = fmt.Sprintf(". %d more version(s) were read the same way: %s", n, strings.Join(forged[1:], ", ")), "them"
	}
	return fmt.Errorf("refusing to prune dataset %s, so nothing was changed: %w: %s%s. Find out who wrote %s before "+
		"you prune, balance or restore the dataset", datasetID, manifest.ErrManifestDowngrade,
		unclaimedSealText("version "+first.uploadID, first.src), more, them)
}

// encryptedPruneRefusal is prune's refusal of datasetID, under bucket and
// prefix, for the versions with an encrypted manifest, encrypted: it names
// the first, counts the rest, and names the `dataset versions` that marks
// them all (#1937).
func encryptedPruneRefusal(bucket, prefix, datasetID string, encrypted []string) error {
	first := "version " + encrypted[0]
	if n := len(encrypted) - 1; n > 0 {
		first += fmt.Sprintf(", and %d more", n)
	}
	return fmt.Errorf("prune does not yet support encrypted-manifest datasets: %d version(s) of dataset %s have an "+
		"encrypted manifest (%s), and `cargoship dataset versions %s --dataset-id %s` marks them",
		len(encrypted), datasetID, first, shellArg("s3://"+bucket+"/"+prefix), shellArg(datasetID))
}

type datasetSummary struct {
	DatasetID    string `json:"dataset_id"`
	Versions     int    `json:"versions"`
	HeadUploadID string `json:"head_upload_id"`
	HeadOrdinal  int    `json:"head_version"`
	// Files and Bytes are the dataset's current contents: the head version
	// with its chain merged in (#1254), not the head's own delta.
	Files   int64     `json:"files"`
	Bytes   int64     `json:"bytes"`
	Updated time.Time `json:"updated"`

	head *manifest.Manifest
}

func newDatasetListCmd() *cobra.Command {
	var region string
	var asJSON bool
	var trustKeys manifestKeys // #2300
	cmd := &cobra.Command{
		Use:   "list S3_URL",
		Short: "List datasets under an S3 prefix",
		Long: `List the datasets under an S3 prefix, newest first.

FILES and SIZE are each dataset's current contents, every version merged, not
the newest version's changes ('dataset versions' lists those).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			bucket, prefix, err := parseS3URL(args[0])
			if err != nil {
				return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1309
			}
			s3Client, kmsClient, err := datasetClients(ctx, region, bucket)
			if err != nil {
				return err
			}
			all, unreadable, sources, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
			if err != nil {
				return err
			}
			warnDatasetKeys(ctx, s3Client, cmd.ErrOrStderr(), all, sources, "", trustKeys) // #2300
			// #1428: each row is a dataset's newest version, and a manifest
			// that can't be read could be any dataset's newest, or a dataset
			// of its own.
			if len(unreadable) > 0 {
				return listDatasetsUnreadableError(unreadable)
			}
			fetch := inMemoryFetch(all)

			// Group by dataset identity; track the head (highest version, then
			// most recent) per dataset.
			byDataset := map[string]*datasetSummary{}
			for _, m := range all {
				id, derr := manifest.DatasetIDOf(ctx, m, fetch)
				if derr != nil {
					id = m.UploadID // fall back to the upload's own id if the chain can't resolve
				}
				s := byDataset[id]
				if s == nil {
					s = &datasetSummary{DatasetID: id}
					byDataset[id] = s
				}
				s.Versions++
				if m.VersionOrdinal > s.HeadOrdinal ||
					(m.VersionOrdinal == s.HeadOrdinal && m.CreatedAt.After(s.Updated)) {
					s.HeadUploadID, s.HeadOrdinal = m.UploadID, m.VersionOrdinal
					s.Files, s.Bytes, s.Updated, s.head = m.TotalFiles, m.TotalBytes, m.CreatedAt, m
				}
			}
			summaries := make([]*datasetSummary, 0, len(byDataset))
			for _, s := range byDataset {
				// #1254: an incremental head records only its changes, so a 3-file
				// v1 plus a 1-file v2 listed as 1 file. Count the merged dataset;
				// a chain that can't be resolved keeps the head's own counts.
				if eff, err := manifest.ResolveEffective(ctx, s.head, fetch); err == nil {
					s.Files, s.Bytes = eff.TotalFiles, eff.TotalBytes
				}
				summaries = append(summaries, s)
			}
			sort.Slice(summaries, func(i, j int) bool { return summaries[i].Updated.After(summaries[j].Updated) })

			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(summaries)
			}
			if len(summaries) == 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No datasets found under s3://%s/%s\n", bucket, prefix)
				return nil
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-40s %8s %6s %10s  %s\n", "DATASET", "VERSIONS", "FILES", "SIZE", "UPDATED")
			for _, s := range summaries {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-40s %8d %6d %10s  %s\n",
					s.DatasetID, s.Versions, s.Files, humanize.Bytes(uint64(s.Bytes)), humanize.Time(s.Updated))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	addTrustManifestKeyFlag(cmd, &trustKeys)
	return cmd
}

type datasetVersion struct {
	Version   int       `json:"version"`
	UploadID  string    `json:"upload_id"`
	SyncType  string    `json:"sync_type"`
	Files     int64     `json:"files"`
	Bytes     int64     `json:"bytes"`
	CreatedAt time.Time `json:"created_at"`
	// #1937: whether the version's manifest is encrypted (--encrypt-manifest),
	// which `dataset prune` refuses a dataset for, and whether it could be
	// read. An unreadable one is an encrypted manifest this caller couldn't
	// decrypt, and its version, type, files, size and time aren't known.
	ManifestEncrypted bool `json:"manifest_encrypted"`
	Readable          bool `json:"readable"`

	err error // why it couldn't be read, when it couldn't (#1937 review)
}

// datasetVersionsOf returns the versions of datasetID among all, the
// manifests under a prefix that could be read, and unreadable, those that
// couldn't, for `dataset versions` (#1937). It also returns the unreadable
// manifests it doesn't list: encrypted, those encrypted manifests whose
// dataset can't be told, and other, the rest.
//
// An encrypted manifest names its dataset only inside, so one this caller
// can't decrypt is listed only where its dataset is known without it: when
// its upload ID is datasetID, the dataset's first version, or a version that
// was read names it as the one it builds on. Can't decrypt means for want of
// kms:Decrypt (manifest.ErrEncryptedManifest): a manifest that couldn't be
// read any other way, as one substituted from another upload, is in other,
// for #1428's warning, which names its error (#1937 review).
//
// sources is, by upload ID, the object each of all was read from: a version
// read from an encrypted manifest object is marked encrypted whatever its
// content records (manifestSealed, #2452).
func datasetVersionsOf(ctx context.Context, datasetID string, all []*manifest.Manifest,
	sources map[string]manifest.ManifestSource, unreadable []unreadableManifest) (versions []datasetVersion, encrypted,
	other []unreadableManifest) {
	fetch := inMemoryFetch(all)
	parents := make(map[string]bool)
	for _, m := range all {
		id, derr := manifest.DatasetIDOf(ctx, m, fetch)
		if derr != nil {
			id = m.UploadID
		}
		if id != datasetID {
			continue
		}
		if m.PreviousManifestID != "" {
			parents[m.PreviousManifestID] = true
		}
		versions = append(versions, datasetVersion{
			Version: m.VersionOrdinal, UploadID: m.UploadID, SyncType: m.SyncType,
			Files: m.TotalFiles, Bytes: m.TotalBytes, CreatedAt: m.CreatedAt,
			ManifestEncrypted: manifestSealed(m, sources), Readable: true,
		})
	}
	for _, u := range unreadable {
		switch {
		case !errors.Is(u.Err, manifest.ErrEncryptedManifest):
			other = append(other, u)
		case u.UploadID == datasetID || parents[u.UploadID]:
			versions = append(versions, datasetVersion{UploadID: u.UploadID, ManifestEncrypted: true, err: u.Err})
		default:
			encrypted = append(encrypted, u)
		}
	}
	return versions, encrypted, other
}

// encryptedUnreadableWarning is the warning of `dataset versions` that names
// the encrypted manifests under the prefix it couldn't decrypt and doesn't
// list, each of them (#1937).
func encryptedUnreadableWarning(u []unreadableManifest) string {
	named := make([]string, len(u))
	for i, m := range u {
		named[i] = "upload " + m.UploadID + " (encrypted manifest)"
	}
	return fmt.Sprintf("⚠️  WARNING: %d encrypted upload manifest(s) under this prefix couldn't be decrypted (the first: %v). "+
		"Only its own manifest names a version's dataset, so without kms:Decrypt on its key this command can't tell "+
		"which dataset an encrypted manifest belongs to, and any of these could be a version missing below: %s\n",
		len(u), u[0].Err, strings.Join(named, ", "))
}

// manifestForm is the MANIFEST column of `dataset versions` (#1937).
func (v datasetVersion) manifestForm() string {
	switch {
	case !v.Readable:
		return "encrypted, unreadable"
	case v.ManifestEncrypted:
		return "encrypted"
	}
	return "plain"
}

func newDatasetVersionsCmd() *cobra.Command {
	var region, datasetID string
	var asJSON bool
	var trustKeys manifestKeys // #2300
	cmd := &cobra.Command{
		Use:   "versions S3_URL --dataset-id ID",
		Short: "List the versions of one dataset, newest first",
		Long: `List the versions of one dataset, newest first.

MANIFEST (manifest_encrypted and readable in --json) says whether each
version's manifest is plain or encrypted (--encrypt-manifest), which 'dataset
prune' refuses a dataset for. A manifest stored encrypted is marked encrypted,
and prune refuses it, even when its content doesn't record manifest
encryption: CargoShip records that in every manifest it encrypts, so another
writer stored that one. Only its own manifest names a version's dataset, so
without kms:Decrypt on the key of an encrypted one this command can't tell
which dataset it belongs to. It lists such a version, as "encrypted,
unreadable", only when its dataset is known without it: the dataset's first
version, whose upload ID is the dataset ID, or one a version it read builds
on. Its version, type, files, size and time are then unknown, and a warning on
stderr names it with its error. Another warning names each of the others under
the prefix. An encrypted manifest that can't be read for any other reason (a
throttle, a KMS error, or one that fails its binding to its upload, as a
manifest copied from another upload does) isn't listed: the warning for
unreadable manifests names it with its error.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			if datasetID == "" {
				return fmt.Errorf("%w: --dataset-id is required (see 'cargoship dataset list')", ErrUsage)
			}
			bucket, prefix, err := parseS3URL(args[0])
			if err != nil {
				return fmt.Errorf("%w: invalid S3 URL: %w", ErrUsage, err) // #1309
			}
			s3Client, kmsClient, err := datasetClients(ctx, region, bucket)
			if err != nil {
				return err
			}
			all, unreadable, sources, err := listUploadManifestSources(ctx, s3Client, kmsClient, bucket, prefix)
			if err != nil {
				return err
			}
			warnDatasetKeys(ctx, s3Client, cmd.ErrOrStderr(), all, sources, datasetID, trustKeys) // #2300
			versions, encrypted, unreadable := datasetVersionsOf(ctx, datasetID, all, sources, unreadable)
			// #1428: a manifest that can't be read could be a version of this
			// dataset, missing from the list. Say so, on stderr.
			warnVersionsUnreadable(cmd.ErrOrStderr(), unreadable)
			if len(encrypted) > 0 {
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), encryptedUnreadableWarning(encrypted))
			}
			// #1937 review: what it couldn't read of a version it lists.
			for _, v := range versions {
				if !v.Readable {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  WARNING: version %s is listed as encrypted, unreadable: %v\n",
						v.UploadID, v.err)
				}
			}
			if len(versions) == 0 {
				return fmt.Errorf("no dataset %q found under s3://%s/%s", datasetID, bucket, prefix)
			}
			// Newest first: by version ordinal, then creation time. One that
			// couldn't be read has neither, so it is last.
			sort.Slice(versions, func(i, j int) bool {
				if versions[i].Version != versions[j].Version {
					return versions[i].Version > versions[j].Version
				}
				return versions[i].CreatedAt.After(versions[j].CreatedAt)
			})

			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(versions)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Dataset %s — %d version(s):\n", datasetID, len(versions))
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-6s %-28s %-12s %6s %10s  %-16s  %s\n", "VER", "UPLOAD ID", "TYPE",
				"FILES", "SIZE", "CREATED", "MANIFEST")
			for _, v := range versions {
				ver := fmt.Sprintf("v%d", v.Version)
				if v.Version == 0 {
					ver = "—" // legacy upload without a recorded ordinal
				}
				st := v.SyncType
				if st == "" {
					st = "full"
				}
				files, size, created := strconv.FormatInt(v.Files, 10), humanize.Bytes(uint64(v.Bytes)), humanize.Time(v.CreatedAt)
				if !v.Readable {
					ver, st, files, size, created = "—", "—", "—", "—", "—" // #1937: not known
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%-6s %-28s %-12s %6s %10s  %-16s  %s\n",
					ver, v.UploadID, st, files, size, created, v.manifestForm())
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&datasetID, "dataset-id", "", "Dataset ID to list versions of (from 'cargoship dataset list')")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	addTrustManifestKeyFlag(cmd, &trustKeys)
	return cmd
}
