package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// setBackupSSE gives in, prune's CopyObject of a manifest (stored at key) to
// its .pre-compact.bak, the manifest's encryption (#1086). A copy without SSE
// fields gets the bucket default, not the source's, so the backup of a
// manifest stored SSE-KMS under the upload's --kms-key-id landed under SSE-S3.
// It uses sse, how the manifest was stored when prune read it, with its
// algorithm and Bucket Key setting (#2614 review: a dataset stored with
// aws:kms:dsse or a Bucket Key had its backup stored with neither), SSE-S3
// as well (the #2638 review, round 3): the backup was stored as the
// compaction is, under the key its data was found under, so a manifest a
// read refuses, stored outside KMS and compacted with
// --trust-plaintext-manifest, had a backup that read as genuine with no
// flag once put back in its place. A zero sse takes the source object's own
// KMS key, and a source with none keeps the bucket default.
func setBackupSSE(ctx context.Context, s3Client *s3.Client, bucket, key string, sse manifest.StoredSSE,
	in *s3.CopyObjectInput) error {
	if sse.Algorithm == types.ServerSideEncryptionAes256 {
		in.ServerSideEncryption = types.ServerSideEncryptionAes256
		in.SSEKMSKeyId, in.BucketKeyEnabled = nil, nil
		return nil
	}
	if sse.KMS() {
		in.ServerSideEncryption = sse.Algorithm
		in.SSEKMSKeyId = nil
		if sse.KMSKeyID != "" {
			in.SSEKMSKeyId = aws.String(sse.KMSKeyID)
		}
		in.BucketKeyEnabled = nil
		if sse.BucketKey {
			in.BucketKeyEnabled = aws.Bool(true)
		}
		return nil
	}
	head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return fmt.Errorf("read the manifest's encryption before backing it up: %w", err)
	}
	switch head.ServerSideEncryption {
	case types.ServerSideEncryptionAwsKms, types.ServerSideEncryptionAwsKmsDsse:
		in.ServerSideEncryption = head.ServerSideEncryption
		in.SSEKMSKeyId = head.SSEKMSKeyId
		in.BucketKeyEnabled = head.BucketKeyEnabled
	}
	return nil
}

// compactionMetaKey is the metadata key by which a .pre-compact.bak records,
// with the value compactionChecked, that the prune that made it checked its
// compaction, and found it good (#1858 review round 3): the compaction
// stands, and the backup is no longer the version's way back. Until then
// that prune may undo the compaction, which chains the version to the
// versions the backup builds on again, so another prune keeps them
// (backupChains). #1858 review round 4: so does a backup whose compaction
// couldn't be checked, or couldn't be undone: it may be the only manifest of
// the version as it was, and the error that left it says to store it
// again. A backup a release before v0.52.0 made records nothing.
const (
	compactionMetaKey = "cargoship-compaction"
	compactionChecked = "checked"
)

// markCompactionChecked records on the backup at bakKey that its compaction
// is checked, and won't be undone (compactionMetaKey), by a copy of the
// backup onto itself with that metadata, the headers of the manifest it is a
// copy of, and its encryption (setBackupSSE, of sse, how that manifest was
// stored when prune read it: the #2638 review, round 3). etag is the backup's, as the compaction made it. warn gets the
// warning when it can't.
func markCompactionChecked(ctx context.Context, warn io.Writer, s3Client *s3.Client, bucket, bakKey, etag string,
	sse manifest.StoredSSE) {
	in := &s3.CopyObjectInput{
		Bucket:            aws.String(bucket),
		Key:               aws.String(bakKey),
		CopySource:        aws.String(bucket + "/" + bakKey),
		MetadataDirective: types.MetadataDirectiveReplace,
		Metadata:          map[string]string{compactionMetaKey: compactionChecked},
		ContentType:       aws.String("application/json"),
		ContentEncoding:   aws.String("gzip"),
	}
	if manifest.ETagGiven(etag) {
		in.CopySourceIfMatch = aws.String(etag)
	}
	err := setBackupSSE(ctx, s3Client, bucket, bakKey, sse, in)
	if err == nil {
		_, err = s3Client.CopyObject(ctx, in)
	}
	if err != nil {
		_, _ = fmt.Fprintf(warn, "Warning: couldn't record on s3://%s/%s, the backup of a compaction, that prune is done "+
			"checking the compaction: %v. While it doesn't, a prune keeps the versions it builds on\n", bucket, bakKey, err)
	}
}

// markCheckedAdvice says how to record by hand on the backup at bakKey that
// its compaction is checked, as markCompactionChecked does, so a prune no
// longer keeps the versions it builds on, and to keep the backup where it is
// (the review of #2665, round 6, finding 1). Prune's advice was to copy it
// elsewhere and delete it. A compaction before v0.55.0 records nowhere else
// that it is one (manifest.Manifest.Compaction), and once its backup was
// gone, a balance took one whose merged entries are in a layout it doesn't
// recognize for wholly its own, and deleted chunks a merged version names
// (manifest.NoteCompactionBackup).
func markCheckedAdvice(bucket, bakKey string) string {
	return fmt.Sprintf("record on the backup that its compaction is checked, as prune does once its check passes, and "+
		"keep it where it is: balance reads it to tell that the version is a compaction, which lists other versions' "+
		"entries (`aws s3api copy-object --bucket %s --key %s --copy-source %s --metadata-directive REPLACE "+
		"--metadata %s=%s --content-type application/json --content-encoding gzip`, adding the "+
		"--server-side-encryption, --ssekms-key-id and --bucket-key-enabled that `aws s3api head-object --bucket %s "+
		"--key %s` shows, so the copy keeps the backup's encryption)", shellArg(bucket), shellArg(bakKey),
		shellArg(copyObjectSource(bucket, bakKey)), compactionMetaKey, compactionChecked, shellArg(bucket), shellArg(bakKey))
}

// copyObjectSource is the --copy-source of `aws s3api copy-object` for key
// in bucket: each segment of the key escaped, as S3 reads it as a URL path.
func copyObjectSource(bucket, key string) string {
	segments := strings.Split(key, "/")
	for i, seg := range segments {
		segments[i] = url.PathEscape(seg)
	}
	return bucket + "/" + strings.Join(segments, "/")
}

// putBackupBackCommand is the command that stores the backup at bakKey, the
// version's manifest from before its compaction, at key, the version's
// manifest, again, as the undo of the compaction does, and what to add to
// it (the #3184 review, round 1): one plain command, each argument quoted
// for the platform's shell (shellArg), as #3146's are. It replaces the
// backup's metadata, which marks it a backup, and is to keep the backup's
// encryption, as markCheckedAdvice's copy is.
func putBackupBackCommand(bucket, bakKey, key string) string {
	return fmt.Sprintf("`aws s3api copy-object --bucket %s --key %s --copy-source %s --metadata-directive REPLACE "+
		"--content-type application/json --content-encoding gzip`, adding the --server-side-encryption, "+
		"--ssekms-key-id and --bucket-key-enabled that `aws s3api head-object --bucket %s --key %s` shows, so the "+
		"copy keeps the backup's encryption", shellArg(bucket), shellArg(key), shellArg(copyObjectSource(bucket, bakKey)),
		shellArg(bucket), shellArg(bakKey))
}

// manifestSeen is what an object of a version's manifest that prune read,
// or sent, is, which says whether a backup beside the version marks a
// compaction (backupRule).
type manifestSeen int

const (
	// seenCompaction is a manifest prune read that records no
	// previous_manifest_id, as a compaction does.
	seenCompaction manifestSeen = iota
	// seenSent is the compaction this prune sent.
	seenSent
	// seenParent is a manifest prune read that builds on the version before
	// it (previous_manifest_id), which no compaction does.
	seenParent
	// seenGone is no manifest of the version.
	seenGone
)

// seenObject is an object of a version's manifest that prune read, or
// sent: what it is (seen), and how to tell that the manifest is still that
// object (check: readCheck, compactionCheck), "" when nothing can, as S3
// gave no ETag for it.
type seenObject struct {
	seen  manifestSeen
	check string
}

// seenRead is the manifest at key that prune read, what it is (seen), with
// the ETag S3 gave it, etag.
func seenRead(seen manifestSeen, bucket, key, etag string) seenObject {
	return seenObject{seen: seen, check: readCheck(bucket, key, etag)}
}

// readCheck says how to tell that the manifest at key is still the object
// prune read, whose ETag S3 gave as etag: by that ETag, which `aws s3api
// head-object` prints. "" when S3 gave none (manifest.ETagGiven): nothing
// then tells.
//
// #3162: the check read the manifest's content, `(set -o pipefail; aws s3
// cp … - | gunzip | jq -er …)`, a pipe PowerShell doesn't run, which needs
// gunzip and jq. Whether a manifest is a compaction is what prune read of
// it; what the user checks is only that the manifest is still that object.
//
// The #3201 review, round 2: it named the ETag as prune read it, and the
// command printed JSON, where S3's quoted ETag is "\"…\"", and a store's
// listing may give it without the quotes that its HEAD gives: the two
// never matched, and the user, told the manifest changed, ran prune again,
// which said the same. The command prints the ETag alone (--query ETag
// --output text), and the value to compare it to is in that form: the ETag
// as manifest.ETagValue reads it, in S3's quotes, or bare on a store that
// gives ETags without them.
func readCheck(bucket, key, etag string) string {
	if !manifest.ETagGiven(etag) {
		return ""
	}
	v := manifest.ETagValue(etag)
	return fmt.Sprintf("read its ETag (`aws s3api head-object --bucket %s --key %s --query ETag --output text`), "+
		"and compare it to \"%s\" (or to %s, on a store that gives ETags without quotes)", shellArg(bucket),
		shellArg(key), v, v)
}

// backupRule says what to do with the backup at bakKey of the version
// whose manifest is at key, by the one rule every message of prune's gives
// (the review of #2665, round 7). A backup beside a compaction, a manifest
// that records no previous_manifest_id (and, from v0.55.0, a compaction
// record), marks it: it is kept, marked checked (keep, markCheckedAdvice
// when ""), as balance reads it to tell a compaction a release before
// v0.55.0 stored. One beside a manifest that builds on the version before
// it, as when prune stopped after the backup and before the compaction, or
// once the backup was stored over the compaction, marks nothing: it is
// deleted, as while it is there no prune compacts the version (the
// If-None-Match of storeCompactionBackup) and a writer that can't read its
// manifests takes the version for compacted (throughCompaction).
//
// seen are the objects of the version's manifest that prune read or sent.
// The message names the branch of each, and the check that the manifest
// is still that object, as the user acts later. #3162: a manifest that is
// another object changed since, and prune is run again, which reads it
// again; with none, prune couldn't tell, and the same. A manifest's content
// isn't read to tell, as the pipe to gunzip and jq of the review of #2665,
// round 8, read it, which PowerShell doesn't run.
func backupRule(bucket, key, bakKey, keep string, seen ...seenObject) string {
	at := "s3://" + bucket + "/" + key
	if len(seen) == 1 && seen[0].seen == seenGone {
		return fmt.Sprintf("The version's manifest, %s, is gone, so the backup marks no compaction: delete it (`aws "+
			"s3api delete-object --bucket %s --key %s`), copying it elsewhere first if you want the version's "+
			"manifest from before the compaction", at, shellArg(bucket), shellArg(bakKey))
	}
	if keep == "" {
		keep = markCheckedAdvice(bucket, bakKey)
	}
	if len(seen) == 0 {
		return fmt.Sprintf("Whether the backup marks a compaction depends on the version's manifest, %s, which prune "+
			"can't tell: neither mark the backup nor delete it, and run prune again once the manifest can be read, "+
			"which %s", at, backupNamedAgain)
	}
	var b strings.Builder
	checked := 0
	for i, o := range seen {
		lead := "Or it "
		if i == 0 {
			lead = "The version's manifest, " + at + ", "
		}
		what, branch := seenBranch(o.seen, bucket, bakKey, keep)
		if o.check == "" {
			_, _ = fmt.Fprintf(&b, "%s%s, but S3 gave no ETag for it, so nothing tells whether the manifest there now "+
				"is that object. ", lead, what)
			continue
		}
		checked++
		_, _ = fmt.Fprintf(&b, "%s%s. Check whether it is still that object: %s. If it matches, %s. ", lead, what,
			o.check, branch)
	}
	if checked == 0 {
		return b.String() + "So neither mark the backup nor delete it: which it marks can be told only on a store " +
			"that gives ETags"
	}
	unmatched := "If it doesn't match"
	if checked > 1 {
		unmatched = "If it matches none of these"
	}
	return b.String() + unmatched + ", the manifest changed since: neither mark the backup nor delete it, and run " +
		"prune again, which " + backupNamedAgain + ". If it can't be checked (S3 refuses the read, or the key is " +
		"gone), neither mark the backup nor delete it, and run prune again once the manifest can be read"
}

// backupNamedAgain is what a prune run again does of a backup another's
// advice named (backupRule): a prune, and its dry run, once it has made its
// plan, names each backup its listing finds that records no check
// (takeCensus, the #3201 review, rounds 2, 5 and 6), and says what to do
// with one only where the backup stops what that prune does, by what it
// reads of the version's manifest then (round 3). A prune refused before
// it has made its plan names none.
const backupNamedAgain = "reads the manifest again, and, once it has made its plan, names the backup, with what " +
	"to do with it where the backup stops what that prune does"

// seenBranch returns what seen is of a version's manifest, as backupRule
// says it, and what to do with the backup at bakKey beside it: keep it, as
// keep says, beside a compaction, or delete it.
func seenBranch(seen manifestSeen, bucket, bakKey, keep string) (what, branch string) {
	marks := "the backup marks the compaction: " + keep
	switch seen {
	case seenSent:
		return "may be the compaction this prune sent (a compaction records no previous_manifest_id)", marks
	case seenParent:
		return "built on the version before it when prune read it (it records a previous_manifest_id)",
			fmt.Sprintf("the backup marks no compaction: delete it (`aws s3api delete-object --bucket %s --key %s`), "+
				"as while it is there no prune compacts the version, and a writer that can't read its manifests "+
				"takes the version for compacted", shellArg(bucket), shellArg(bakKey))
	}
	return "was a compaction when prune read it (it records no previous_manifest_id)", marks
}

// pendingBackup is a .pre-compact.bak that doesn't record that its
// compaction is checked: the manifest it is a copy of, its key, and when it
// was stored, which is when its compaction began.
type pendingBackup struct {
	m      *manifest.Manifest
	key    string
	stored time.Time
}

// pendingBackupsOf returns the backups beside the manifest of version id
// under prefix that don't record that their compaction is checked
// (compactionMetaKey). A compaction backs up a manifest.json.gz only.
//
// #1858 review round 4: it looks beside both of the keys a version's
// manifest may have, the normalized one and the one a release before #1012
// used ("<prefix>//uploads/…"): a release before v0.52.0 stored the
// compaction of a version read from the latter at the former, and left its
// backup beside the original. Each backup's HEAD is read first, as its
// metadata is there, and its GET only when it doesn't record the check: a
// backup a lifecycle rule moved to an archive storage class can't be read by
// a GET until it is restored, and stopped every prune. One that doesn't
// record it, and can't be read, still stops the prune: the error says how to
// get past it.
//
// read is the object of the version's manifest, a self-contained one,
// that prune read: backupChains asks only of those, so an error that says
// what to do with a backup names the branch of a compaction (backupRule),
// and the ETag of that object (#3162).
func pendingBackupsOf(ctx context.Context, s3Client *s3.Client, bucket, prefix, id string,
	read manifest.ManifestSource) ([]pendingBackup, error) {
	var out []pendingBackup
	for _, base := range manifest.UploadsPrefixes(prefix) {
		key := base + id + "/" + manifest.ManifestFileNameGZ + preCompactBackupSuffix
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
		case head.Metadata[compactionMetaKey] == compactionChecked:
			continue
		}
		m, err := readPendingBackup(ctx, s3Client, bucket, key, read, head)
		if err != nil {
			return nil, err
		}
		if m != nil {
			// #2139 review of 374d890b, H1: marked as the manifest package's
			// reads mark one moved from a rooted prefix.
			_, _ = manifest.HeldRooted(ctx, s3Client, bucket, prefix, m)
			out = append(out, pendingBackup{m: m, key: key, stored: aws.ToTime(head.LastModified)})
		}
	}
	return out, nil
}

// readPendingBackup reads the manifest the backup at key, whose HEAD is
// head, is a copy of, or nil when the backup records by then that its
// compaction is checked, or is gone (#1858 review round 5): an undo removes
// it once it is stored, and the check that a kept version's manifest is the
// one listed, before any delete, finds the undo. read is the version's
// manifest as prune read it.
func readPendingBackup(ctx context.Context, s3Client *s3.Client, bucket, key string, read manifest.ManifestSource,
	head *s3.HeadObjectOutput) (*manifest.Manifest, error) {
	got, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if manifest.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		if class, ok := archivedBackup(head, err); ok {
			return nil, archivedBackupError(bucket, key, read, class, err)
		}
		return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}
	defer func() { _ = got.Body.Close() }()
	if got.Metadata[compactionMetaKey] == compactionChecked {
		return nil, nil // the prune that made it recorded its check since the HEAD
	}
	data, err := io.ReadAll(io.LimitReader(got.Body, manifest.MaxManifestObjectBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
	}
	if int64(len(data)) > manifest.MaxManifestObjectBytes {
		err = fmt.Errorf("it exceeds %d bytes", manifest.MaxManifestObjectBytes)
	}
	var m *manifest.Manifest
	if err == nil {
		m, err = manifest.FromJSONAuto(data)
	}
	if err != nil {
		return nil, unreadableBackupError(bucket, key, read, err)
	}
	return m, nil
}

// archivedBackupError is the error of a GET of the backup at key, beside
// the self-contained version whose manifest prune read as read, that S3
// answers with err as it does for an object in class, an archive storage
// class it isn't restored from (archivedBackup). The review of #2665,
// round 8: it said to restore the backup, keep it and run prune again, but
// a backup restored is still one that records no check, so every prune
// kept the versions it builds on and exited 1, until the restore expired
// and the GET failed again. Once restored, it is marked checked
// (markCheckedAdvice), as the interrupted compaction's is.
func archivedBackupError(bucket, key string, read manifest.ManifestSource, class string, err error) error {
	return fmt.Errorf("read s3://%s/%s: %w. The backup is in %s, which S3 serves no GET of until it is restored, and it "+
		"doesn't record that its compaction is checked, so prune can't tell which versions it builds on. %s. Then run "+
		"prune again", bucket, key, err, class, backupRule(bucket, read.Key, key,
		"restore it (S3 RestoreObject), and once it is restored, "+markCheckedAdvice(bucket, key)+": restored alone, it "+
			"still records no check, and every prune keeps the versions it builds on and exits 1",
		seenRead(seenCompaction, bucket, read.Key, read.ETag)))
}

// unreadableBackupError is the error of a backup at key, beside the
// self-contained version whose manifest prune read as read, that isn't a
// manifest prune can read (err): an *unreadableBackup, which delete tells
// apart from a read S3 failed (backupUnusable, #2826).
func unreadableBackupError(bucket, key string, read manifest.ManifestSource, err error) error {
	return &unreadableBackup{err: fmt.Errorf("s3://%s/%s, which a prune leaves beside a version it compacts, isn't a "+
		"manifest prune can read (%w), so which versions it builds on can't be told. %s. Then run prune again", bucket,
		key, err, backupRule(bucket, read.Key, key, "", seenRead(seenCompaction, bucket, read.Key, read.ETag)))}
}

// unreadableBackup is the error unreadableBackupError returns: err, which
// says which backup and why.
type unreadableBackup struct{ err error }

// Error says which backup isn't a manifest prune can read, and why.
func (e *unreadableBackup) Error() string { return e.err.Error() }

// Unwrap returns the error unreadableBackupError made.
func (e *unreadableBackup) Unwrap() error { return e.err }

// archivedBackup reports whether err, the error of a GET of a backup whose
// HEAD is head, is S3's answer for an object in an archive storage class
// that isn't restored (403 InvalidObjectState), and names where the backup
// is, from head.
func archivedBackup(head *s3.HeadObjectOutput, err error) (string, bool) {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "InvalidObjectState" {
		return "", false
	}
	switch {
	case head.ArchiveStatus != "":
		return fmt.Sprintf("the %s tier of the %s storage class", head.ArchiveStatus, head.StorageClass), true
	case head.StorageClass != "":
		return fmt.Sprintf("the %s storage class", head.StorageClass), true
	}
	return "an archive storage class", true
}

// backupPin is a version that the backup at key, stored at stored, of a
// compaction of version of that may still be undone, builds on. manifestKey
// is where of's manifest is read from, and manifestETag the ETag S3 gave it
// then (#3162), "" for none.
type backupPin struct {
	of, key, manifestKey, manifestETag string
	stored                             time.Time
}

// String says which backup p is, and when it was stored.
func (p backupPin) String(bucket string) string {
	return fmt.Sprintf("s3://%s/%s (LastModified %s)", bucket, p.key, p.stored.UTC().Format(time.RFC3339))
}

// interruptedCompactionAdvice says when a prune leaves the backup of pin
// that doesn't record its check, and what to do with it when no prune is
// running (#1858 review round 4). The compaction is good when every object
// it names is stored, which the run that follows checks before it deletes
// anything; when one isn't, the backup is the version as it was.
//
// The version is one prune read as self-contained (backupChains), so the
// advice names the branch of a compaction (backupRule, the review of #2665,
// round 7).
func interruptedCompactionAdvice(bucket string, pin backupPin) string {
	return fmt.Sprintf("A prune leaves such a backup while it runs, and for good when it is interrupted, when it can't "+
		"check its compaction or record that it did, or when it can't undo it (that prune says so); a release before "+
		"v0.52.0 records no check. If no prune is running (the backup's LastModified is when its compaction began), "+
		"it is left over. %s. Then run prune again. If prune then finds that version %s names a data object that isn't stored, store "+
		"the backup at s3://%s/%s again: it is that version's manifest from before the compaction. The version then "+
		"isn't compacted: its manifest is a copy of the backup, which builds on the version before it, so delete the "+
		"backup: until then a prune doesn't compact the version.", backupRule(bucket, pin.manifestKey, pin.key, "",
		seenRead(seenCompaction, bucket, pin.manifestKey, pin.manifestETag)), pin.of, bucket, pin.manifestKey)
}

// backupChains returns, by upload ID, the versions among byID that a
// pending backup (pendingBackupsOf) beside any of from, self-contained
// versions, builds on (#1858 review round 3). A version with a pending
// backup builds on the backup's chain too: the prune that compacted it may
// still undo the compaction, and chain it to those versions again. The
// chain is followed through byID, and at each self-contained version on it,
// through that version's pending backups too. A version in skip, compacted
// and checked by the prune asking, has none. sources are where byID was
// read from, by upload ID. Backups are read after the manifests they are
// beside: a compaction makes its backup before it writes, and removes it
// only after it has checked or undone the compaction.
func backupChains(ctx context.Context, s3Client *s3.Client, bucket, prefix string, from []*manifest.Manifest,
	byID map[string]*manifest.Manifest, sources map[string]manifest.ManifestSource, skip map[string]bool) (map[string]backupPin, error) {
	pins, _, err := backupChainsOf(ctx, s3Client, bucket, prefix, from, byID, sources, skip, nil)
	return pins, err
}

// backupUnread is a version whose backups couldn't be read (backupChainsOf),
// and why.
type backupUnread struct {
	of  string
	err error
}

// backupChainsOf is backupChains, but a read of a version's backups that
// fails with an error unusable takes is said in unread, with that version,
// and the others are read on, so one backup that can't be used hides no
// other's pins (the #2839 review, round 2, finding 2). A nil unusable takes
// none, as backupChains reads them.
func backupChainsOf(ctx context.Context, s3Client *s3.Client, bucket, prefix string, from []*manifest.Manifest,
	byID map[string]*manifest.Manifest, sources map[string]manifest.ManifestSource, skip map[string]bool,
	unusable func(error) bool) (map[string]backupPin, []backupUnread, error) {
	pins := map[string]backupPin{}
	var unread []backupUnread
	read := map[string]bool{}
	var queue []string
	for _, m := range from {
		if m.PreviousManifestID == "" {
			queue = append(queue, m.UploadID)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if read[id] || skip[id] {
			continue
		}
		read[id] = true
		read := sources[id]
		if read.Key == "" {
			read = manifest.ManifestSource{Bucket: bucket, Key: manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)}
		}
		baks, err := pendingBackupsOf(ctx, s3Client, bucket, prefix, id, read)
		if err != nil {
			if unusable == nil || !unusable(err) {
				return nil, nil, err
			}
			unread = append(unread, backupUnread{of: id, err: err})
			continue
		}
		for _, bak := range baks {
			for cur := bak.m.PreviousManifestID; cur != ""; {
				m, listed := byID[cur]
				if _, seen := pins[cur]; seen || !listed {
					break
				}
				pins[cur] = backupPin{of: id, key: bak.key, manifestKey: read.Key, manifestETag: read.ETag,
					stored: bak.stored}
				if m.PreviousManifestID == "" {
					queue = append(queue, cur)
				}
				cur = m.PreviousManifestID
			}
		}
	}
	return pins, unread, nil
}

// pinnedVersions returns the versions of pruned that pins names, in order.
func pinnedVersions(pruned []*manifest.Manifest, pins map[string]backupPin) []*manifest.Manifest {
	var out []*manifest.Manifest
	for _, m := range pruned {
		if _, ok := pins[m.UploadID]; ok {
			out = append(out, m)
		}
	}
	return out
}

// byUploadID indexes ms by upload ID.
func byUploadID(ms []*manifest.Manifest) map[string]*manifest.Manifest {
	out := make(map[string]*manifest.Manifest, len(ms))
	for _, m := range ms {
		out[m.UploadID] = m
	}
	return out
}

// keptListedWithNoETag returns the refusal of a prune to delete anything
// when a self-contained version of keep, which it keeps, was listed with no
// ETag (sources, by upload ID), or nil. The #3184 review, round 1: nothing
// to compare is no answer. keptChainsRefusal skipped such a version, and a
// prune deleted the versions an undo had made it build on again since it
// was listed. Round 2: a dry run refuses it too (checkPruneRewrites), as
// --execute does.
func keptListedWithNoETag(keep []*manifest.Manifest, sources map[string]manifest.ManifestSource, bucket string) error {
	for _, m := range keep {
		if src := sources[m.UploadID]; m.PreviousManifestID == "" && !manifest.ETagGiven(src.ETag) {
			return fmt.Errorf("refusing to delete anything: the store gave no ETag for the manifest of version %s, "+
				"which this prune keeps, s3://%s/%s, when prune listed it, so whether another command stored another "+
				"manifest of it while prune checked it, such as the undo of a compaction, can't be told, and nothing "+
				"was deleted: %w", m.UploadID, bucket, termsafe.Line(src.Key), manifest.ErrConditionNotApplicable)
		}
	}
	return nil
}

// keptChainsRefusal returns the refusal of a prune of plan to delete
// anything once it has listed the manifests again, after, read from
// sources, or nil (#1858 review round 3). own are the versions the prune
// compacted and checked itself. It refuses when:
//
//   - A kept version, as listed, builds on a version the prune removes:
//     another command stored a manifest of it from before a compaction again,
//     as an undo does. The listing was compared by which versions it holds
//     only, so a prune that had planned while the version was compacted
//     removed the versions it built on again.
//   - The pending backup of a kept self-contained version (backupChains)
//     builds on a version the prune removes: the prune that compacted it may
//     still undo the compaction.
//   - A kept self-contained version's manifest isn't the object listed: an
//     undo between the listing and the backup's read removes the backup,
//     and only the manifest says then what the version builds on. Or it
//     can't be told, as the store gave no ETag for it (the #3184 review,
//     round 1).
func keptChainsRefusal(ctx context.Context, s3Client *s3.Client, bucket, prefix string, plan *manifest.PrunePlan,
	after []*manifest.Manifest, sources map[string]manifest.ManifestSource, own map[string]bool) error {
	byID := byUploadID(after)
	kept := make(map[string]bool, len(plan.Keep))
	for _, m := range plan.Keep {
		kept[m.UploadID] = true
	}
	pruned := byUploadID(plan.Prune)
	var self []*manifest.Manifest
	for _, k := range plan.Keep {
		m, ok := byID[k.UploadID]
		if !ok {
			continue
		}
		if p := prunedAncestor(m, kept, pruned, byID); p != nil {
			return fmt.Errorf("refusing to delete anything: version %s, which this prune keeps, builds on version %s, which "+
				"it removes (another command stored a manifest of it from before a compaction again while prune ran, as the "+
				"undo of a compaction does), so nothing was deleted; run prune again to plan against the versions as they "+
				"are now", m.UploadID, p.UploadID)
		}
		if m.PreviousManifestID == "" {
			self = append(self, m)
		}
	}
	pins, err := backupChains(ctx, s3Client, bucket, prefix, self, byID, sources, own)
	if err != nil {
		return fmt.Errorf("refusing to delete anything: the backups beside the kept versions can't be read, so nothing was "+
			"deleted: %w", err)
	}
	if ps := pinnedVersions(plan.Prune, pins); len(ps) > 0 {
		p := ps[0]
		pin := pins[p.UploadID]
		return fmt.Errorf("refusing to delete anything: version %s, which this prune removes, is one that the compaction of "+
			"version %s, which it keeps, may still be undone onto: the backup %s, which a prune leaves beside the "+
			"version it compacts until it has checked the compaction, builds on it. Nothing was deleted. Run prune "+
			"again once that prune is done. %s", p.UploadID, pin.of, pin.String(bucket), interruptedCompactionAdvice(bucket, pin))
	}
	if err := keptListedWithNoETag(self, sources, bucket); err != nil {
		return err
	}
	for _, m := range self {
		src := sources[m.UploadID]
		head, err := s3Client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(src.Key)})
		if err != nil && !manifest.IsNotFound(err) {
			return fmt.Errorf("refusing to delete anything: whether the manifest of version %s, which this prune keeps, is "+
				"still the one listed can't be told, so nothing was deleted: %w", m.UploadID, err)
		}
		if err != nil || !manifest.SameETag(aws.ToString(head.ETag), src.ETag) {
			return fmt.Errorf("refusing to delete anything: the manifest of version %s, which this prune keeps, changed while "+
				"prune checked it (another command stored another manifest of it, such as the undo of a compaction), so "+
				"nothing was deleted; run prune again to plan against the versions as they are now", m.UploadID)
		}
	}
	return nil
}
