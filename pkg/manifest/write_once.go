package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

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

// putManifestObject stores a manifest object, body, as opts say. in.Body reads
// body.
func putManifestObject(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte, opts []WriteOption) error {
	var o writeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if !o.createOnly {
		_, err := client.PutObject(ctx, in)
		return err
	}
	cond := *in
	cond.IfNoneMatch = aws.String("*")
	_, err := client.PutObject(ctx, &cond)
	var apiErr smithy.APIError
	if err == nil || !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.ErrorCode() {
	case "PreconditionFailed", "ConditionalRequestConflict":
		// 409 ConditionalRequestConflict: another conditional write to the key
		// was in progress, so it exists or is about to.
		exists := fmt.Errorf("%w: s3://%s/%s: %w", ErrManifestExists, aws.ToString(in.Bucket), aws.ToString(in.Key), err)
		// #1515: or this write stored it. When the first attempt's response
		// is lost (a timeout, a reset connection), the SDK sends the same
		// bytes again, and the retry finds the object the first one stored.
		ours, rerr := storedBody(ctx, client, in, body)
		if rerr != nil {
			return fmt.Errorf("%w (couldn't read it back to check whether this write stored it: %v)", exists, rerr)
		}
		if ours {
			return nil
		}
		return exists
	case "NotImplemented":
		s, ok := in.Body.(io.Seeker)
		if !ok {
			return err // the first attempt read the body; a retry would store it empty
		}
		if _, serr := s.Seek(0, io.SeekStart); serr != nil {
			return fmt.Errorf("rewind manifest body: %w", serr)
		}
		_, err = client.PutObject(ctx, in)
	}
	return err
}

// storedBody reports whether the object at in's key is body, byte for byte: the
// object an earlier attempt of this same write stored (#1515). A manifest's
// bytes name its upload ID, and an encrypted one's carry a data key drawn for
// this write, so another upload's manifest doesn't match. It reads at most one
// byte more than body.
func storedBody(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, body []byte) (bool, error) {
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: in.Bucket, Key: in.Key})
	if err != nil {
		return false, err
	}
	defer func() { _ = out.Body.Close() }()
	got, err := io.ReadAll(io.LimitReader(out.Body, int64(len(body))+1))
	if err != nil {
		return false, err
	}
	return bytes.Equal(got, body), nil
}
