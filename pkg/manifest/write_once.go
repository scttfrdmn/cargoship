package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

// WriteOption changes how UploadToS3 and UploadToS3WithEncryption store a
// manifest.
type WriteOption func(*writeOptions)

type writeOptions struct {
	createOnly bool
	unchanged  *ManifestSource
	sent       *SentObject
	at         string
}

func applyWriteOptions(opts []WriteOption) writeOptions {
	var o writeOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// AtKey stores the manifest at key instead of at its current location
// (UploadKey): key is one of the keys a read of it tries for the name the
// write stores, at the current location or where a writer before #1012 put
// it ("<p>//uploads/…" for a prefix typed with a trailing slash, "/uploads/…"
// at a bucket root). A write given any other key fails, and stores nothing.
//
// A rewrite of a manifest read from the legacy location goes back there, so
// the version has one manifest (#1858 review round 4): prune's compaction
// stored its rewrite at the current location, which readers try first, and
// left the original at the legacy one with its backup beside it, which no
// reader of the version's manifest looked beside.
func AtKey(key string) WriteOption {
	return func(o *writeOptions) { o.at = key }
}

// writeKey is the key a write of upload id's object name under prefix
// stores, as opts say (AtKey).
func writeKey(prefix, id, name string, opts []WriteOption) (string, error) {
	at := applyWriteOptions(opts).at
	if at == "" {
		return UploadKey(prefix, id, name), nil
	}
	if !slices.Contains(uploadKeyCandidates(prefix, id, name), at) {
		return "", fmt.Errorf("refusing to write manifest %s at %q: it is not where a read of its %s looks", id, at, name)
	}
	return at, nil
}

// IfUnchanged stores the manifest only if the object at its key is the one
// src, a read with DownloadOptions.ETag, found, with an S3 conditional write,
// so a rewrite can't replace a manifest another writer stored since the read
// (#1791). Two balances of one upload each stored their manifest, and the
// last one's left the other's new chunks named by nothing.
//
//   - When src read the key the write stores, it sends If-Match: src.ETag.
//   - When the read tried that key first and found nothing there (a manifest
//     an earlier release stored at another key), it sends If-None-Match: *.
//   - Otherwise there's nothing to match, and the write is a plain one: src
//     read another bucket, or has no ETag.
//
// A write that finds the object changed, or gone, fails with
// ErrManifestChanged, unless the object there is byte for byte the one this
// write sent: an attempt whose response was lost stored it (#1515). As with
// CreateOnly, a store that doesn't implement conditional writes
// (NotImplemented) gets a plain write.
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
// (NotImplemented) gets a plain write: the caller's check that the upload ID
// was unused is then the only guard.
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
// size and ETag.
func (s ObjectStamp) SameObject(o ObjectStamp) bool {
	return s.Key == o.Key && s.Size == o.Size && strings.Trim(s.ETag, `"`) == strings.Trim(o.ETag, `"`)
}

// Stamp is the object a successful write stored (#1830). ok is false when
// the write failed, or sent nothing.
func (s *SentObject) Stamp() (stamp ObjectStamp, ok bool) {
	if s == nil || s.ETag == "" {
		return ObjectStamp{}, false
	}
	return ObjectStamp{Key: s.Key, Size: int64(len(s.Body)), ETag: s.ETag}, true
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

// GuardsWriteOf reports whether IfUnchanged(src) makes a write of m's
// compressed manifest, encrypted or not, stored as opts say (AtKey),
// conditional: false when src read the key the write stores and the store
// gave no ETag, or src read another bucket (#1852). Such a write is a plain
// one, and replaces a manifest another writer stored since the read, so a
// caller says so. A write opts make fail stores nothing, and is guarded.
func (src ManifestSource) GuardsWriteOf(m *Manifest, encrypted bool, opts ...WriteOption) bool {
	name := ManifestFileNameGZ
	if encrypted {
		name = EncryptedManifestFileNameGZ
	}
	key, err := writeKey(m.Prefix, m.UploadID, name, opts)
	if err != nil {
		return true
	}
	cond := &s3.PutObjectInput{Bucket: aws.String(m.Bucket), Key: aws.String(key)}
	return unchangedCondition(cond, src, manifestReadOrder(m.Prefix, m.UploadID))
}

// unchangedCondition sets cond's precondition for an IfUnchanged(src) write
// (see IfUnchanged). order is the keys a read of the manifest tries, in turn
// (manifestReadOrder). It reports false when there's no condition to set. An
// order that differs from the reader's can only make it send If-None-Match to
// a key that holds an object, which fails the write: nothing is lost.
func unchangedCondition(cond *s3.PutObjectInput, src ManifestSource, order []string) bool {
	key := aws.ToString(cond.Key)
	if src.Bucket != aws.ToString(cond.Bucket) {
		return false
	}
	if src.Key == key {
		if src.ETag == "" {
			return false
		}
		cond.IfMatch = aws.String(src.ETag)
		return true
	}
	if i, j := slices.Index(order, key), slices.Index(order, src.Key); i >= 0 && j > i {
		cond.IfNoneMatch = aws.String("*")
		return true
	}
	return false
}

// putManifestObject stores a manifest object, body, as opts say. in.Body reads
// body. order is the keys a read of the manifest tries, in turn
// (manifestReadOrder), for IfUnchanged. A write recorded with RecordSent
// records the stored object's ETag once it succeeds (#1830).
func putManifestObject(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, order []string, opts []WriteOption) error {
	o := applyWriteOptions(opts)
	if o.sent != nil {
		*o.sent = SentObject{Bucket: aws.ToString(in.Bucket), Key: aws.ToString(in.Key), Body: body}
	}
	etag, err := putManifestBody(ctx, client, in, body, order, o)
	if err == nil && o.sent != nil {
		o.sent.ETag = etag
	}
	return err
}

// putManifestBody is putManifestObject's write. It returns the ETag of the
// object stored.
func putManifestBody(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, order []string,
	o writeOptions) (string, error) {
	cond := *in
	switch {
	case o.createOnly:
		cond.IfNoneMatch = aws.String("*")
	case o.unchanged != nil && unchangedCondition(&cond, *o.unchanged, order):
	default:
		out, err := client.PutObject(ctx, in)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ETag), nil
	}
	out, err := client.PutObject(ctx, &cond)
	if err == nil {
		return aws.ToString(out.ETag), nil
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return "", err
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
	case "NotImplemented":
		s, ok := in.Body.(io.Seeker)
		if !ok {
			return "", err // the first attempt read the body; a retry would store it empty
		}
		if _, serr := s.Seek(0, io.SeekStart); serr != nil {
			return "", fmt.Errorf("rewind manifest body: %w", serr)
		}
		out, err := client.PutObject(ctx, in)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ETag), nil
	}
	return "", err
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
//   - NotImplemented: a plain write, as CreateOnly's.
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
	case "NotImplemented":
		s, ok := in.Body.(io.Seeker)
		if !ok {
			return "", err // the first attempt read the body; a retry would store it empty
		}
		if _, serr := s.Seek(0, io.SeekStart); serr != nil {
			return "", fmt.Errorf("rewind manifest body: %w", serr)
		}
		out, perr := client.PutObject(ctx, in)
		if perr != nil {
			return "", perr
		}
		return aws.ToString(out.ETag), nil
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
