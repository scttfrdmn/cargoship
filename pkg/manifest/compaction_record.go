package manifest

import (
	"context"
	"fmt"
	"strings"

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
// The review of #2665, round 4, finding 2: a compaction before v0.55.0
// records nothing that says it was compacted but the entries of the versions
// it merged, whose keys name those versions' uploads. One whose merged
// entries are all in a layout EntryOwners doesn't recognize was taken for
// wholly its own, and a balance moved those files and deleted the chunks it
// vacated, which can be the merged versions'. Since v0.55.0 a compaction
// records itself (Manifest.Compaction), and either record is enough; one
// before then whose backup is gone is taken for wholly its own still.
//
// It looks only for a manifest whose entries EntryOwners would take as its
// own though some of their keys name no upload (takesUnnamedAsOwn): for any
// other the backup changes nothing, so nothing is read. A manifest that
// records its compaction is not one of those. A HEAD that fails
// but as a missing object's does is a *CompactionBackupUnknownError, and m
// is left as it was read: a backup that may be stored isn't taken as gone,
// nor for there. The caller decides what that unknown allows.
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
			return "", &CompactionBackupUnknownError{Bucket: bucket, Key: k, UploadID: m.UploadID, Err: err}
		}
	}
	return "", nil
}

// CompactionBackupUnknownError is NoteCompactionBackup's error when the HEAD
// of an upload's compaction backup fails but as a missing object's, so
// whether dataset prune compacted the upload, and so whether its manifest
// may list another upload's entries, can't be told. The review of #2665,
// round 5: S3 answers a HEAD of a missing key with 403, as it answers one it
// denies, to a caller without s3:ListBucket on the bucket, so a role that
// may read the prefix's objects and not list them gets it for every upload
// prune didn't compact. The error says so.
type CompactionBackupUnknownError struct {
	// Bucket and Key are the backup's location the HEAD asked.
	Bucket, Key string
	// UploadID is the upload whose backup it is.
	UploadID string
	// Err is the HEAD's error.
	Err error
}

// Error says what can't be told, why, and the permission that lets a HEAD
// tell a missing backup from a denied one.
func (e *CompactionBackupUnknownError) Error() string {
	return fmt.Sprintf("couldn't tell whether dataset prune compacted upload %s, and so whether its manifest may "+
		"list another upload's entries: the HEAD of its compaction backup s3://%s/%s failed: %v. S3 answers a HEAD "+
		"of a missing key with 403, as it answers one it denies, to a caller without s3:ListBucket on the bucket: "+
		"with s3:ListBucket, the HEAD tells a missing backup from one it can't read", e.UploadID, e.Bucket, e.Key, e.Err)
}

// Unwrap returns the HEAD's error.
func (e *CompactionBackupUnknownError) Unwrap() error { return e.Err }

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

// CompactionBackupSuffix is the suffix of the backup a prune stores of a
// version's manifest, beside it, before it compacts the version (#1013):
// uploads/<id>/manifest.json.gz.pre-compact.bak.
const CompactionBackupSuffix = ".pre-compact.bak"

// NamesOtherUploads reports whether m names, by a file's or a chunk's key, a
// chunk under another upload's uploads/<id>/, as a version dataset prune
// compacted does: it lists the chunks of the versions it merged. Such a
// manifest's shard statistics count only its own version's chunks
// (MergeChain doesn't recompute them), so list and info sum its chunks for
// its compressed size (#2679).
func NamesOtherUploads(m *Manifest) bool { return namesOtherUploads(m) }

// namesOtherUploads reports whether m names, by Files[].S3Key or
// Chunks[].S3Key, a chunk under another upload's uploads/<id>/: a compaction
// does, merging its versions. The deduplication index isn't read
// (FileReferences): its keys are the upload's own, and go stale.
func namesOtherUploads(m *Manifest) bool {
	other := func(key string) bool {
		u := uploadOfKey(m.Prefix, m.Bucket, key)
		return u != "" && u != m.UploadID
	}
	for i := range m.Chunks {
		if other(m.Chunks[i].S3Key) {
			return true
		}
	}
	for i := range m.Files {
		if other(m.Files[i].S3Key) {
			return true
		}
	}
	return false
}

// uploadOfKey is the <id> of the uploads/<id>/ a chunk key of a manifest
// that records prefix and bucket is under, "" when it isn't under one.
func uploadOfKey(prefix, bucket, key string) string {
	rel := ResolveObjectKey(prefix, bucket, key)
	if p := strings.Trim(prefix, "/"); p != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(rel, p+"/"); !ok {
			return ""
		}
	}
	rel = strings.TrimLeft(rel, "/")
	rest, ok := strings.CutPrefix(rel, "uploads/")
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	return id
}
