package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// LegacyManifestAPI is the S3 surface RemoveLegacyManifests needs; *s3.Client
// satisfies it.
type LegacyManifestAPI interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

// KeptLegacyManifest is a legacy copy of a manifest that RemoveLegacyManifests
// left in place under KeepLegacyCopiesStoredAfter.
type KeptLegacyManifest struct {
	// Key is the copy's key.
	Key string
	// Stored and CurrentStored are when S3 last stored the copy and the
	// current manifest, by their LastModified: zero when S3 gave none.
	Stored, CurrentStored time.Time
}

// LegacyRemoveOption changes which legacy copies RemoveLegacyManifests
// removes.
type LegacyRemoveOption func(*legacyRemoval)

type legacyRemoval struct {
	kept         *[]KeptLegacyManifest
	head         **s3.HeadObjectOutput
	unrestorable error
}

// UnlessRestorable makes RemoveLegacyManifests delete nothing when err isn't
// nil, and return it, wrapped, naming the copy, once it finds a legacy copy
// it would delete: err is why the restore, which stores current again should
// the delete take it, can't run, as its write would be on condition of an
// ETag the caller doesn't hold (the #3184 review, round 1). Such a restore
// ran only after the delete, and failed, leaving the version with no
// manifest. With no legacy copy there it deletes nothing anyway, and err is
// not returned.
func UnlessRestorable(err error) LegacyRemoveOption {
	return func(o *legacyRemoval) { o.unrestorable = err }
}

// KeepLegacyCopiesStoredAfter makes RemoveLegacyManifests leave in place
// each legacy copy that S3 stored after the current manifest, by both
// objects' LastModified (S3's clock), or that it can't tell of, as S3 gave
// no LastModified, and record it in kept (#2063 review round 2, R4). S3
// gives the time to the second, so one stored in the same second as the
// manifest is removed. A release before v0.44.0 reads and writes only the legacy key, so
// such a copy can be the manifest it stored since, the only one that names
// its chunks.
func KeepLegacyCopiesStoredAfter(kept *[]KeptLegacyManifest) LegacyRemoveOption {
	return func(o *legacyRemoval) { o.kept = kept }
}

// RecordCurrentHead makes RemoveLegacyManifests record in head its HEAD of
// current, made before it removes anything (#2841). The restore runs once
// the removal took current's body, when what is there shows nothing of how
// it was stored, so a restore that stores current again as S3 reported it
// stored then, rather than as this run would store what it writes, reads
// it from head: set by then, as each time the HEAD succeeds.
func RecordCurrentHead(head **s3.HeadObjectOutput) LegacyRemoveOption {
	return func(o *legacyRemoval) { o.head = head }
}

// RemoveLegacyManifests deletes the copies of an upload's manifest that a
// writer before #1012 stored at the legacy location ("p//uploads/<id>/…", or
// "/uploads/<id>/…" at a bucket root), once the manifest has been rewritten at
// current, its normalized key. Call it only after that write succeeded.
//
// #1171: balance --execute on such an archive stored the updated manifest at
// the normalized key and deleted the vacated chunks, but left the old manifest
// at the legacy key. Listers that walk both forms saw a stale manifest naming
// deleted chunks.
//
// Some S3-compatible stores fold "//" into "/", so the legacy key and current
// can be one object. A legacy key that reports current's ETag, one S3 gave
// both, is that object and is left alone. Where a HEAD, of the key or of
// current, gives no ETag, nothing tells it is or isn't, so it is kept, and
// nothing is deleted: the error, an *UntoldLegacyCopiesError, names it
// (legacyCopies). A store can also fold only the object bodies, keeping
// each key's metadata apart, as the Substrate emulator did before v0.136.0
// (#2142): after deleting, current is read back, and if it no longer holds
// what was written, restore stores it again.
//
// With KeepLegacyCopiesStoredAfter, a copy S3 stored after current is kept,
// and with RecordCurrentHead, its HEAD of current is recorded, for restore.
// It returns the keys it deleted.
func RemoveLegacyManifests(ctx context.Context, c LegacyManifestAPI, bucket, prefix, uploadID, current string,
	restore func(context.Context) error, opts ...LegacyRemoveOption) ([]string, error) {
	o := legacyRemovalOf(opts)
	head, copies, untold, err := legacyCopies(ctx, c, bucket, prefix, uploadID, current, o)
	if err != nil {
		return nil, err
	}
	if kept := slices.Concat(copies, untold); len(kept) > 0 && o.unrestorable != nil {
		return nil, fmt.Errorf("the legacy manifest %s isn't deleted, as %s couldn't be stored again should "+
			"deleting it take that too: %w", kept[0], current, o.unrestorable)
	}
	if len(untold) > 0 {
		return nil, &UntoldLegacyCopiesError{Current: current, Keys: untold}
	}
	var removed []string
	for _, key := range copies {
		if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
			return removed, fmt.Errorf("delete legacy manifest %s: %w", key, err)
		}
		removed = append(removed, key)
	}
	if len(removed) == 0 {
		return nil, nil
	}

	if intact, err := objectHolds(ctx, c, bucket, current, aws.ToInt64(head.ContentLength)); err != nil || !intact {
		if rerr := restore(ctx); rerr != nil {
			return removed, fmt.Errorf("the manifest %s did not survive removing its legacy copies, and storing it again failed: %w", current, rerr)
		}
	}
	return removed, nil
}

// LegacyManifestCopies returns the keys of the legacy copies of an upload's
// manifest that RemoveLegacyManifests, with opts, finds and doesn't keep for
// KeepLegacyCopiesStoredAfter, deleting none, so that a run that can't
// delete them, or a dry run, says which it keeps (the #3184 review, round 2,
// 3): each it would delete, and then each it keeps as the store gave no
// ETag to tell it from current (round 3). UnlessRestorable doesn't apply.
func LegacyManifestCopies(ctx context.Context, c LegacyManifestAPI, bucket, prefix, uploadID, current string,
	opts ...LegacyRemoveOption) ([]string, error) {
	_, copies, untold, err := legacyCopies(ctx, c, bucket, prefix, uploadID, current, legacyRemovalOf(opts))
	return slices.Concat(copies, untold), err
}

// UntoldLegacyCopiesError is RemoveLegacyManifests' error when a HEAD, of a
// legacy key of the manifest or of current, gave no ETag, so whether the key
// is a copy of current or current itself, on a store that keeps both keys as
// one object, can't be told (the #3184 review, round 3). Keys are those
// keys, and nothing is deleted: a delete of current itself left the version
// with no manifest, and the restore, on condition of an ETag, found nothing
// to store it over.
type UntoldLegacyCopiesError struct {
	// Current is the manifest's key, and Keys the legacy keys kept.
	Current string
	Keys    []string
}

// Error says which keys are kept, and why.
func (e *UntoldLegacyCopiesError) Error() string {
	return fmt.Sprintf("kept the pre-#1012 manifest %s: the store gave no ETag on a HEAD of it, or of %s, so whether "+
		"it is a copy of that manifest or the manifest itself under another key, as on a store that keeps both keys "+
		"as one object, can't be told, and deleting it could delete the manifest", strings.Join(e.Keys, ", "),
		e.Current)
}

// legacyRemovalOf is opts applied.
func legacyRemovalOf(opts []LegacyRemoveOption) legacyRemoval {
	var o legacyRemoval
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// legacyCopies returns current's HEAD, recorded in o.head, and the keys of
// the legacy copies of the upload's manifest to delete, each one stored
// that isn't current and that o doesn't keep (o.kept), as
// RemoveLegacyManifests says, and, in untold, those stored that it can't
// tell from current (sortLegacyKeys).
func legacyCopies(ctx context.Context, c LegacyManifestAPI, bucket, prefix, uploadID, current string,
	o legacyRemoval) (head *s3.HeadObjectOutput, copies, untold []string, err error) {
	head, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(current)})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("check the stored manifest %s before removing its legacy copies: %w", current, err)
	}
	if o.head != nil {
		*o.head = head
	}
	copies, untold, err = sortLegacyKeys(ctx, c, bucket, prefix, uploadID, current, head, o)
	return head, copies, untold, err
}

// sortLegacyKeys HEADs each legacy key of the upload's manifest, and
// returns those stored that are copies of current, whose HEAD is head, and
// that o doesn't keep, and, in untold, those it can't tell from current. A
// nil head is a current not stored yet, as before a dry run's write, which
// gives it an ETag of its own (UntoldLegacyCopies).
//
// The #3184 review, round 2, 1: a copy is current only by ETags that S3
// gave both HEADs, and that are equal. With none given, "" matched "", and
// a copy was taken for current and left, unsaid: UnlessRestorable's guard
// was never reached, and a balance deleted the chunks the copy names. Round
// 3: and a copy is another object only by ETags given both, and unequal.
// With none on current's HEAD, every key was a copy, and on a store that
// folds the keys, and gives no ETag on a HEAD, the delete took current.
// Round 4, 1: given and equal as manifest.SameETag takes them, so one ETag
// quoted in one HEAD and bare in the other is one, and one of only quotes
// is none.
func sortLegacyKeys(ctx context.Context, c LegacyManifestAPI, bucket, prefix, uploadID, current string,
	head *s3.HeadObjectOutput, o legacyRemoval) (copies, untold []string, err error) {
	etag, told := "", head == nil
	if head != nil {
		etag = aws.ToString(head.ETag)
		told = manifest.ETagGiven(etag)
	}
	normalized := manifest.UploadsPrefix(prefix)
	for _, key := range manifest.ManifestObjectKeys(prefix, uploadID) {
		if key == current || strings.HasPrefix(key, normalized) {
			continue // the current location, not a legacy copy
		}
		h, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		if err != nil {
			if isObjectNotFound(err) {
				continue
			}
			return nil, nil, fmt.Errorf("check legacy manifest %s: %w", key, err)
		}
		switch at := aws.ToString(h.ETag); {
		case !told || !manifest.ETagGiven(at):
			untold = append(untold, key) // nothing tells whether it is current
			continue
		case manifest.SameETag(at, etag):
			continue // the store keeps both keys as one object: it is current
		}
		if o.kept != nil && head != nil {
			at, cur := aws.ToTime(h.LastModified), aws.ToTime(head.LastModified)
			if at.IsZero() || cur.IsZero() || at.After(cur) {
				*o.kept = append(*o.kept, KeptLegacyManifest{Key: key, Stored: at, CurrentStored: cur})
				continue
			}
		}
		copies = append(copies, key)
	}
	return copies, untold, nil
}

// UntoldLegacyCopies returns the *UntoldLegacyCopiesError that
// RemoveLegacyManifests, run once the manifest is stored at current, returns,
// by HEADs alone, deleting nothing, or nil, or the error of a HEAD that
// failed: so that a dry run says what the run it stands for keeps, and
// exits as it does (the #3184 review, round 4, 2). That run's error came
// only after its write, and its dry run, which made no such check, exited
// 0. current needn't be stored yet, as where the manifest was read at a
// legacy key: the write then gives it an ETag of its own, and a key is
// untold when its own HEAD gives none.
func UntoldLegacyCopies(ctx context.Context, c LegacyManifestAPI, bucket, prefix, uploadID, current string) error {
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(current)})
	switch {
	case isObjectNotFound(err):
		head = nil
	case err != nil:
		return fmt.Errorf("check the stored manifest %s before telling its legacy copies from it: %w", current, err)
	}
	_, untold, err := sortLegacyKeys(ctx, c, bucket, prefix, uploadID, current, head, legacyRemoval{})
	switch {
	case err != nil:
		return err
	case len(untold) > 0:
		return &UntoldLegacyCopiesError{Current: current, Keys: untold}
	}
	return nil
}

// objectHolds reports whether key reads back as size bytes.
func objectHolds(ctx context.Context, c LegacyManifestAPI, bucket, key string, size int64) (bool, error) {
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return false, err
	}
	defer func() { _ = out.Body.Close() }()
	n, err := io.Copy(io.Discard, io.LimitReader(out.Body, size+1))
	if err != nil {
		return false, err
	}
	return n == size, nil
}

// isObjectNotFound reports whether err is S3's answer for a missing key.
func isObjectNotFound(err error) bool {
	var nf *types.NotFound
	var nsk *types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nsk) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey")
}
