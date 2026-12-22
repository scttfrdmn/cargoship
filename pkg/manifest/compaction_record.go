package manifest

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// ObjectHeadClient is what NoteCompactionBackup reads with: the HEAD of a
// key.
type ObjectHeadClient interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// NoteCompactionBackup looks for the record dataset prune keeps of a version
// it compacted: the backup of the version's manifest it stores beside it
// before it compacts the version (CompactionBackupSuffix, at each key
// compactionBackupKeys names), and keeps once the compaction is done. When
// it finds one, m is taken for a manifest that may list another upload's
// entries (EntryOwners), and key says where it is.
//
// The review of #2665, round 4, finding 2: a compacted manifest records
// nothing that says it was compacted but the entries of the versions it
// merged, whose keys name those versions' uploads. One whose merged entries
// are all in a layout EntryOwners doesn't recognize was taken for wholly its
// own, and a balance moved those files and deleted the chunks it vacated,
// which can be the merged versions'.
//
// It looks only for a manifest whose entries EntryOwners would take as its
// own though some of their keys name no upload (takesUnnamedAsOwn): for any
// other the backup changes nothing, so nothing is read. A HEAD that fails
// but as a missing object's does is an error, as the check of balanced files
// takes it (rebalanceChecker.backup): a backup that may be stored isn't
// taken as gone.
func NoteCompactionBackup(ctx context.Context, c ObjectHeadClient, m *Manifest, bucket, readPrefix string) (key string, err error) {
	if m.IsDirectUpload() || !NewEntryOwners(m).takesUnnamedAsOwn() {
		return "", nil
	}
	for _, k := range compactionBackupKeys(m, readPrefix, m.UploadID) {
		_, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
		switch {
		case err == nil:
			m.compacted = true
			return k, nil
		case !isNotFound(err):
			return "", fmt.Errorf("couldn't check for the compaction backup s3://%s/%s, which tells whether dataset "+
				"prune compacted upload %s, and so whether its manifest may list another upload's entries: %w",
				bucket, k, m.UploadID, err)
		}
	}
	return "", nil
}

// compactionBackupKeys are the keys a compaction backup of upload id, of
// manifest m read from readPrefix, may have, beside its manifest: under
// each of UploadsPrefixes(readPrefix), then, for m recording the prefix
// "/p" (IsRootedPrefix) and read from p, under "/p/uploads/"
// (rootedUploadsPrefixOf), or "/p//uploads/" for one that records "/p/"
// (#2545). A release before v0.44.0 stored an upload to s3://b//p there, and
// a prune of it, up to v0.43.1, left its backup beside it.
func compactionBackupKeys(m *Manifest, readPrefix, id string) []string {
	name := ManifestFileNameGZ + CompactionBackupSuffix
	keys := uploadKeyCandidates(readPrefix, id, name)
	if IsRootedPrefix(m.Prefix) && NormalizePrefix(readPrefix) == NormalizePrefix(m.Prefix) {
		keys = append(keys, rootedUploadsPrefixOf(m.Prefix)+id+"/"+name)
	}
	return keys
}
