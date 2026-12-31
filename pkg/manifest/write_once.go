package manifest

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3's ETag of an object's bytes, compared, not for security
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ErrManifestExists is the error UploadToS3 and UploadToS3WithEncryption return,
// wrapped, when a CreateOnly write finds an object already at the manifest's key
// (#1436).
var ErrManifestExists = errors.New("an object already exists at the manifest's key")

// ErrManifestChanged is the error UploadToS3 and UploadToS3WithEncryption
// return, wrapped, when an IfUnchanged write finds the manifest changed since
// it was read: another writer stored a manifest at its key, or deleted it
// (#1791). Nothing this write sent is stored.
var ErrManifestChanged = errors.New("the manifest changed since it was read")

// ErrConditionNotApplicable is the error UploadToS3 and
// UploadToS3WithEncryption return, wrapped, when an IfUnchanged write can't be
// on condition that the manifest read is unchanged: the read was of another
// bucket than the one the write stores, or of a key that a read of the
// manifest doesn't try after the one the write stores (#2090), or of the key
// the write stores, and the store gave no ETag for it (#3150). Nothing is
// sent. Such a write was a plain one, and stored the manifest over whatever
// was there: in a bucket the caller hadn't read, or over a manifest another
// writer stored since the read, the last writer winning.
var ErrConditionNotApplicable = errors.New("the write can't be on condition that the manifest read is unchanged")

// ErrConditionalWritesUnsupported is the error UploadToS3,
// UploadToS3WithEncryption, UploadObjectToS3 and StoreNotBefore return,
// wrapped, when the store answers a CreateOnly or IfUnchanged write
// NotImplemented: it doesn't support S3's conditional writes (#3138).
// The write isn't sent again without its condition: such a write let two
// rewriters from one read both store theirs, the last one winning, and a
// CreateOnly write replace the manifest at its key. The 501 is the answer to
// the SDK's last attempt only: an earlier one, whose answer was lost, may
// have stored the write (the #3146 review, round 2), so a caller that must
// know reads the key back.
var ErrConditionalWritesUnsupported = errors.New("this S3-compatible store doesn't support conditional writes " +
	"(If-None-Match / If-Match), which CargoShip requires so that two writers can't silently overwrite a manifest")

// WriteOption changes how UploadToS3 and UploadToS3WithEncryption store a
// manifest.
type WriteOption func(*writeOptions)

type writeOptions struct {
	createOnly bool
	unchanged  *ManifestSource
	sent       *SentObject
	under      *StoredSSE // StoredUnder's encryption
}

// StoredSSE is how StoredUnder stores a manifest object: under the KMS key
// KMSKeyID, with Algorithm, aws:kms or aws:kms:dsse, and an S3 Bucket Key
// when BucketKey (#2614 review); or with Algorithm AES256, SSE-S3 asked for
// explicitly, as an object is stored again as it was (#2638 review). The
// zero StoredSSE is the bucket's default encryption.
type StoredSSE struct {
	Algorithm types.ServerSideEncryption
	KMSKeyID  string
	BucketKey bool
}

// KMS reports whether s stores an object under a KMS key.
func (s StoredSSE) KMS() bool {
	return s.Algorithm == types.ServerSideEncryptionAwsKms || s.Algorithm == types.ServerSideEncryptionAwsKmsDsse
}

// StoredSSEOf returns how head, a HEAD of an object, reports it stored: the
// zero StoredSSE unless it is under a KMS key.
func StoredSSEOf(head *s3.HeadObjectOutput) StoredSSE {
	s := StoredSSE{Algorithm: head.ServerSideEncryption, KMSKeyID: aws.ToString(head.SSEKMSKeyId),
		BucketKey: aws.ToBool(head.BucketKeyEnabled)}
	if !s.KMS() {
		return StoredSSE{}
	}
	return s
}

// StoredUnder stores the manifest object as sse says, or, for the zero
// StoredSSE, under the bucket's default encryption, whatever KMS key the
// manifest records for its data, which UploadToS3 stores it under otherwise
// (#1016). A writer that stores a manifest of content it didn't write, as
// dataset prune stores a version's compaction, stores it as its data was
// found stored, which a read judges it by (#2614): that the content records
// a key shows only that whoever wrote it chose that one.
func StoredUnder(sse StoredSSE) WriteOption {
	return func(o *writeOptions) { o.under = &sse }
}

// IfUnchanged stores the manifest only if the object at its key is the one
// src, a read with DownloadOptions.ETag, found, with an S3 conditional write,
// so a rewrite can't replace a manifest another writer stored since the read
// (#1791). Two balances of one upload each stored their manifest, and the
// last one's left the other's new chunks named by nothing.
//
//   - When src read the key the write stores, it sends If-Match: src.ETag.
//     When the store gave no ETag, there's nothing to match, and the write
//     fails with ErrConditionNotApplicable before anything is sent (#3150):
//     it was a plain one (#1852), of which a caller warned, so two rewriters
//     from one read both stored theirs, the last one winning, as #3138 found
//     of a store that refuses the condition. CheckRewrite says so before a
//     caller does any of the work the write records.
//   - When the read tried that key first and found nothing there (a manifest
//     an earlier release stored at another key), it sends If-None-Match: *.
//   - Otherwise the condition can't apply, and the write fails with
//     ErrConditionNotApplicable before anything is sent too: src read another
//     bucket than the one the manifest records, where the write goes, or a
//     key that a read of the manifest doesn't try after the one the write
//     stores (#2090). Such a write was a plain one.
//
// A write that finds the object changed, or gone, fails with
// ErrManifestChanged, unless the object there is byte for byte the one this
// write sent: an attempt whose response was lost stored it (#1515). As with
// CreateOnly, a store that doesn't implement conditional writes
// (NotImplemented) fails it with ErrConditionalWritesUnsupported, and it
// isn't sent again without its condition (#3138).
func IfUnchanged(src ManifestSource) WriteOption {
	return func(o *writeOptions) { o.unchanged = &src }
}

// CreateOnly stores the manifest only if no object exists at its key, with an
// S3 conditional write (If-None-Match: *), so a new upload whose ID is already
// in use can't replace that upload's manifest (#1436). The write then fails
// with ErrManifestExists, unless the object there is byte for byte the one
// this write sent: an attempt whose response was lost stored it (#1515). That
// read-back needs s3:GetObject on the key; without it the write fails as
// before. A store that doesn't implement conditional writes
// (NotImplemented) fails it with ErrConditionalWritesUnsupported, and it
// isn't sent again without its condition (#3138). It got a plain write, which
// replaced the manifest at the key, another upload's included.
func CreateOnly() WriteOption {
	return func(o *writeOptions) { o.createOnly = true }
}

// SentObject is a manifest object a write sent: its bucket, its key and its
// bytes, as RecordSent records them.
type SentObject struct {
	Bucket, Key string
	Body        []byte
	// ETag is the stored object's ETag, as S3 returned it to the write that
	// stored it, or to the read-back that found the object this write's
	// (#1515). It is set only once the write succeeds (#1830).
	ETag string
	// Taken is set when a CreateOnly write found an object at the key, read
	// it back, and it was not Body: another upload's manifest. The write
	// failed with ErrManifestExists, and a caller needn't read the key again.
	Taken bool
}

// ObjectStamp is a stored object as a listing reports it: its key, size and
// ETag (#1830). A manifest replaced in place, by other bytes or by a copy of
// another version's manifest, has another size or ETag, which a writer that
// can't read its manifests sees in a listing. The ETag is kept as S3 returns
// it, quotes and all; SameObject compares it without them.
type ObjectStamp struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
	ETag string `json:"etag"`
}

// SameObject reports whether s and o are one stored object: the same key,
// size and ETag (SameETag). The #3184 review, round 2, 1: an ETag that is
// given, as with none, "" matched "".
func (s ObjectStamp) SameObject(o ObjectStamp) bool {
	return s.Key == o.Key && s.Size == o.Size && SameETag(s.ETag, o.ETag)
}

// ETagValue is etag as an ETag test compares it: with the whitespace and
// the double quotes around it trimmed. A store or a proxy in front of it
// may give one object's ETag quoted in one answer and bare in another (the
// #3184 review, round 4, 1). It is for comparisons only: an If-Match, or a
// CopySourceIfMatch, sends the ETag as the store gave it.
func ETagValue(etag string) string {
	return strings.TrimFunc(etag, func(r rune) bool { return r == '"' || unicode.IsSpace(r) })
}

// ETagGiven reports whether etag is an ETag: something is left of it once
// ETagValue trims it. One of only quotes, or whitespace, is none, as "" is
// (the #3184 review, round 4, 1): a write on condition of it, If-Match: "",
// matches nothing.
func ETagGiven(etag string) bool { return ETagValue(etag) != "" }

// SameETag reports whether a and b are both given (ETagGiven) and are one
// ETag, by ETagValue. With none, nothing tells two objects apart, so an
// ETag that isn't given matches nothing, not even another that isn't (the
// #3184 review, rounds 2 and 4).
func SameETag(a, b string) bool {
	v := ETagValue(a)
	return v != "" && v == ETagValue(b)
}

// Stamp is the object a successful write stored (#1830). ok is false when
// the write failed, or sent nothing, or its response gave no ETag
// (ETagGiven).
func (s *SentObject) Stamp() (stamp ObjectStamp, ok bool) {
	if s == nil || !ETagGiven(s.ETag) {
		return ObjectStamp{}, false
	}
	return ObjectStamp{Key: s.Key, Size: int64(len(s.Body)), ETag: s.ETag}, true
}

// Expected is the object a write of s would store, as a listing reports it
// (#1952): its key, its size, and the hex MD5 of its bytes as its ETag, the
// ETag S3 gives an object stored by one PUT that isn't under a KMS key. A
// writer that can't read the key back lists it, and compares.
func (s *SentObject) Expected() ObjectStamp {
	if s == nil {
		return ObjectStamp{}
	}
	sum := md5.Sum(s.Body) //nolint:gosec // nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- S3's ETag of a one-PUT object, compared with a listing, not security
	return ObjectStamp{Key: s.Key, Size: int64(len(s.Body)), ETag: `"` + hex.EncodeToString(sum[:]) + `"`}
}

// RecordSent records in s the object the write sends, before its first
// attempt. A write that failed can have stored it all the same: S3 stored an
// attempt, and the response to it and to every retry was lost. The caller
// reads the key back with s.Stored to tell (#1622). s is left as it was when
// the write fails before it sends anything.
func RecordSent(s *SentObject) WriteOption {
	return func(o *writeOptions) { o.sent = s }
}

// ObjectGetter is the S3 call a read-back of a manifest write needs.
// *s3.Client implements it.
type ObjectGetter interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// Stored reports whether the object at s's key is the one the write sent, byte
// for byte: the check a CreateOnly write makes of the object its retry found
// (#1515). It needs s3:GetObject on the key. An error IsNotFound accepts means
// no object is stored there. When it is the one sent, its ETag is recorded in
// s, as the write records it when its response arrives, so the write has a
// Stamp (#1843 review round 2).
func (s *SentObject) Stored(ctx context.Context, client ObjectGetter) (bool, error) {
	ours, etag, err := storedBody(ctx, client, &s3.PutObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.Key)}, s.Body)
	if ours {
		s.ETag = etag
	}
	return ours, err
}

// Source reads the object at s's key back and reports whether it is the one
// the write sent, byte for byte, with the source of that object and its
// ETag, so a rewrite of the manifest can be stored only if no other writer
// has replaced it since (IfUnchanged, #1853). ok is false when another object
// is there. An error IsNotFound accepts means none is.
func (s *SentObject) Source(ctx context.Context, client ObjectGetter) (src ManifestSource, ok bool, err error) {
	ours, etag, err := storedBody(ctx, client, &s3.PutObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.Key)}, s.Body)
	if err != nil || !ours {
		return ManifestSource{}, false, err
	}
	return ManifestSource{Bucket: s.Bucket, Key: s.Key, ETag: etag}, true, nil
}

// CheckRewrite returns the error an IfUnchanged(src) write of m's compressed
// manifest, encrypted or not, fails with before anything is sent
// (ErrConditionNotApplicable), or nil: so a caller refuses a rewrite before
// it does the work the rewrite records, as balance moves files and prune
// compacts a version. #3150: that includes a read of the key the write
// stores that got no ETag. Such a write was a plain one, of which the
// caller warned (#1852), and it replaced a manifest another writer stored
// since the read.
func (src ManifestSource) CheckRewrite(m *Manifest, encrypted bool) error {
	name := ManifestFileNameGZ
	if encrypted {
		name = EncryptedManifestFileNameGZ
	}
	cond := &s3.PutObjectInput{Bucket: aws.String(m.Bucket), Key: aws.String(UploadKey(m.Prefix, m.UploadID, name))}
	return unchangedCondition(cond, src, manifestReadOrder(m.Prefix, m.UploadID))
}

// unchangedCondition sets cond's precondition for an IfUnchanged(src) write
// (see IfUnchanged). order is the keys a read of the manifest tries, in turn
// (manifestReadOrder). It fails with ErrConditionNotApplicable when the
// condition can't apply (#2090), or src read the key cond stores and has no
// ETag (#3150). An order that differs from the reader's can only make the
// write fail, as it sends If-None-Match to a key that holds an object, or
// isn't sent: nothing is lost.
func unchangedCondition(cond *s3.PutObjectInput, src ManifestSource, order []string) error {
	bucket, key := aws.ToString(cond.Bucket), aws.ToString(cond.Key)
	if src.Bucket != bucket {
		return fmt.Errorf("%w: the write stores s3://%s/%s, the bucket the manifest records, but the manifest "+
			"was read from s3://%s/%s, in another bucket, so nothing is sent", ErrConditionNotApplicable, bucket, key,
			src.Bucket, src.Key)
	}
	if src.Key == key {
		if !ETagGiven(src.ETag) { // the #3184 review, round 4, 1: nor one of quotes alone
			return fmt.Errorf("%w: the write stores s3://%s/%s, where the manifest was read, but the store gave no ETag "+
				"for it when it was read, so the write can't be on condition that it is still the manifest read "+
				"(If-Match), and nothing is sent. S3 gives an ETag for every read; an endpoint in front of it that "+
				"drops the ETag header, as a proxy or an S3-compatible store may, has to pass it on",
				ErrConditionNotApplicable, bucket, key)
		}
		cond.IfMatch = aws.String(src.ETag)
		return nil
	}
	if i, j := slices.Index(order, key), slices.Index(order, src.Key); i >= 0 && j > i {
		cond.IfNoneMatch = aws.String("*")
		return nil
	}
	return fmt.Errorf("%w: the write stores s3://%s/%s, and the manifest was read from s3://%s/%s, which a "+
		"read of it doesn't try after that key, so nothing is sent", ErrConditionNotApplicable, bucket, key, src.Bucket,
		src.Key)
}

// putManifestObject stores a manifest object, body, as opts say. in.Body reads
// body. order is the keys a read of the manifest tries, in turn
// (manifestReadOrder), for IfUnchanged. A write recorded with RecordSent
// records the stored object's ETag once it succeeds (#1830).
func putManifestObject(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, order []string, opts []WriteOption) error {
	var o writeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.under != nil {
		in.ServerSideEncryption, in.SSEKMSKeyId, in.BucketKeyEnabled = "", nil, nil
		if o.under.KMS() {
			in.ServerSideEncryption = o.under.Algorithm
			if o.under.KMSKeyID != "" {
				in.SSEKMSKeyId = aws.String(o.under.KMSKeyID)
			}
			if o.under.BucketKey {
				in.BucketKeyEnabled = aws.Bool(true)
			}
		} else if o.under.Algorithm == types.ServerSideEncryptionAes256 {
			in.ServerSideEncryption = types.ServerSideEncryptionAes256
		}
	}
	// #2090: a condition that can't apply fails the write before anything
	// is sent, so RecordSent records nothing.
	cond := *in
	conditional := o.createOnly || o.unchanged != nil
	switch {
	case o.createOnly:
		cond.IfNoneMatch = aws.String("*")
	case o.unchanged != nil:
		if err := unchangedCondition(&cond, *o.unchanged, order); err != nil {
			return err
		}
	}
	if o.sent != nil {
		*o.sent = SentObject{Bucket: aws.ToString(in.Bucket), Key: aws.ToString(in.Key), Body: body}
	}
	etag, err := putManifestBody(ctx, client, in, &cond, conditional, body, o)
	if err == nil && o.sent != nil {
		o.sent.ETag = etag
	}
	return err
}

// putManifestBody is putManifestObject's write: of in, or, when conditional,
// of cond, in with the precondition o sets. It returns the ETag of the object
// stored.
func putManifestBody(ctx context.Context, client *s3.Client, in, cond *s3.PutObjectInput, conditional bool, body []byte,
	o writeOptions) (string, error) {
	if !conditional {
		out, err := client.PutObject(ctx, in)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ETag), nil
	}
	out, err := client.PutObject(ctx, cond)
	if err == nil {
		return aws.ToString(out.ETag), nil
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return "", err
	}
	if apiErr.ErrorCode() == "NotImplemented" {
		return "", conditionalWritesUnsupported(in, err)
	}
	if !o.createOnly {
		return unchangedWriteFailed(ctx, client, in, body, err, apiErr.ErrorCode())
	}
	switch apiErr.ErrorCode() {
	case "PreconditionFailed", "ConditionalRequestConflict":
		// 409 ConditionalRequestConflict: another conditional write to the key
		// was in progress, so it exists or is about to.
		exists := fmt.Errorf("%w: s3://%s/%s: %w", ErrManifestExists, aws.ToString(in.Bucket), aws.ToString(in.Key), err)
		// #1515: or this write stored it. When the first attempt's response
		// is lost (a timeout, a reset connection), the SDK sends the same
		// bytes again, and the retry finds the object the first one stored.
		ours, etag, rerr := storedBody(ctx, client, in, body)
		if rerr != nil {
			return "", fmt.Errorf("%w (couldn't read it back to check whether this write stored it: %v)", exists, rerr)
		}
		if ours {
			return etag, nil
		}
		if o.sent != nil {
			o.sent.Taken = true
		}
		return "", exists
	}
	return "", err
}

// conditionalWritesUnsupported is the error of a conditional write of in
// that the store answered err, NotImplemented: it doesn't support
// conditional writes (#3138). The write isn't sent again without its
// condition. It was, as a plain PutObject, so that two rewriters from one
// read both stored theirs, the last one winning, and a CreateOnly write
// replaced the manifest at its key. It doesn't say that nothing was stored:
// an earlier attempt, whose answer was lost, may have stored the write (the
// #3146 review, round 2).
func conditionalWritesUnsupported(in *s3.PutObjectInput, err error) error {
	return fmt.Errorf("%w: the store refused the conditional write of s3://%s/%s: %w", ErrConditionalWritesUnsupported,
		aws.ToString(in.Bucket), aws.ToString(in.Key), err)
}

// unchangedWriteFailed is the error of an IfUnchanged write of body, in, that
// S3 answered with err, whose code is code (#1791).
//
//   - 412 PreconditionFailed: the object at the key isn't the one read, so
//     it is read back. If it is body, an earlier attempt of this write stored
//     it, and the write succeeded. Otherwise another writer stored it, and
//     the write fails with ErrManifestChanged. An attempt still in flight
//     can't be stored after this: its precondition fails too.
//   - 404 NoSuchKey, to If-Match: the manifest was deleted. That fails with
//     ErrManifestChanged too.
//
// NotImplemented doesn't reach it: putManifestBody fails it with
// ErrConditionalWritesUnsupported (#3138), as it does CreateOnly's.
//
// Anything else is err, as is a 412 whose read-back fails: whether an earlier
// attempt stored body isn't known. So is 409 ConditionalRequestConflict,
// another conditional write in progress, which may be this write's own. It
// returns the ETag of the object stored when the write succeeded (#1830).
func unchangedWriteFailed(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, err error,
	code string) (string, error) {
	where := "s3://" + aws.ToString(in.Bucket) + "/" + aws.ToString(in.Key)
	switch code {
	case "PreconditionFailed":
		ours, etag, rerr := storedBody(ctx, client, in, body)
		if rerr != nil {
			return "", fmt.Errorf("%s changed since it was read, or this write stored it (couldn't read it back to tell: %v): %w",
				where, rerr, err)
		}
		if ours {
			return etag, nil
		}
		return "", fmt.Errorf("%w: %s: %w", ErrManifestChanged, where, err)
	case "NoSuchKey":
		return "", fmt.Errorf("%w: %s was deleted: %w", ErrManifestChanged, where, err)
	}
	return "", err
}

// storedBody reports whether the object at in's key is body, byte for byte: the
// object an earlier attempt of this same write stored (#1515), and its ETag. A
// manifest's bytes name its upload ID, and an encrypted one's carry a data key
// drawn for this write, so another upload's manifest doesn't match. It reads at
// most one byte more than body.
func storedBody(ctx context.Context, client ObjectGetter, in *s3.PutObjectInput, body []byte) (bool, string, error) {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: in.Bucket, Key: in.Key})
	if err != nil {
		return false, "", err
	}
	defer func() { _ = out.Body.Close() }()
	got, err := io.ReadAll(io.LimitReader(out.Body, int64(len(body))+1))
	if err != nil {
		return false, "", err
	}
	return bytes.Equal(got, body), aws.ToString(out.ETag), nil
}
