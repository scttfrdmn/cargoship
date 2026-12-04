package manifest

import (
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
// with ErrManifestExists. A store that doesn't implement conditional writes
// (NotImplemented) gets a plain write: the caller's check that the upload ID
// was unused is then the only guard.
func CreateOnly() WriteOption {
	return func(o *writeOptions) { o.createOnly = true }
}

// putManifestObject stores a manifest object as opts say.
func putManifestObject(ctx context.Context, client *s3.Client, in *s3.PutObjectInput, opts []WriteOption) error {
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
		return fmt.Errorf("%w: s3://%s/%s: %w", ErrManifestExists, aws.ToString(in.Bucket), aws.ToString(in.Key), err)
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
