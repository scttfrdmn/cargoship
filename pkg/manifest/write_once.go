package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// ErrManifestExists is the error UploadToS3 and UploadToS3WithEncryption return,
// wrapped, when a CreateOnly write finds an object already at the manifest's key
// (#1436).
var ErrManifestExists = errors.New("an object already exists at the manifest's key")

// WriteOption changes how UploadToS3 and UploadToS3WithEncryption store a
// manifest.
type WriteOption func(*writeOptions)

type writeOptions struct {
	createOnly bool
	sent       *SentObject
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
// no object is stored there.
func (s *SentObject) Stored(ctx context.Context, client ObjectGetter) (bool, error) {
	ours, _, err := storedBody(ctx, client, &s3.PutObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.Key)}, s.Body)
	return ours, err
}

// putManifestObject stores a manifest object, body, as opts say. in.Body reads
// body. A write recorded with RecordSent records the stored object's ETag
// once it succeeds (#1830).
func putManifestObject(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, opts []WriteOption) error {
	var o writeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.sent != nil {
		*o.sent = SentObject{Bucket: aws.ToString(in.Bucket), Key: aws.ToString(in.Key), Body: body}
	}
	etag, err := putManifestBody(ctx, client, in, body, o)
	if err == nil && o.sent != nil {
		o.sent.ETag = etag
	}
	return err
}

// putManifestBody is putManifestObject's write. It returns the ETag of the
// object stored.
func putManifestBody(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, o writeOptions) (string, error) {
	if !o.createOnly {
		out, err := client.PutObject(ctx, in)
		if err != nil {
			return "", err
		}
		return aws.ToString(out.ETag), nil
	}
	cond := *in
	cond.IfNoneMatch = aws.String("*")
	out, err := client.PutObject(ctx, &cond)
	if err == nil {
		return aws.ToString(out.ETag), nil
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return "", err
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
