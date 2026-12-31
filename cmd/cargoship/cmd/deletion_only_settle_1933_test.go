package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// deletionManifestGetter answers GetObject with body and etag, or with err,
// and fails as a cancelled read does when its context is done.
type deletionManifestGetter struct {
	body []byte
	etag string
	err  error
	gets int
	key  string
}

func (g *deletionManifestGetter) GetObject(ctx context.Context, in *s3.GetObjectInput,
	_ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	g.gets++
	g.key = aws.ToString(in.Key)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g.err != nil {
		return nil, g.err
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(g.body)), ETag: aws.String(g.etag)}, nil
}

// putResponseError is a PutObject that S3 answered with status and code.
func putResponseError(status int, code string) error {
	return &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "cargoship-test 1933"},
		},
	}}
}

// TestSettleDeletionOnlyWrite pins #1933's outcomes: a deletion-only
// version's failed manifest write is settled by what is at its key, as the
// pipeline's final manifest is (#1622). A write that settled it isn't read
// back, and the key is read on a context the caller's cancel didn't reach.
func TestSettleDeletionOnlyWrite(t *testing.T) {
	sentObject := manifest.SentObject{Bucket: "b", Key: "p/uploads/u/manifest.json.gz", Body: []byte("cargoship-test 1933 manifest")}
	lost := errors.New("failed to upload manifest to S3: request send failed: EOF")
	unsent := errors.New("get credentials: the SSO session has expired (cargoship-test 3136)")
	dialFailed := errors.New("request send failed: dial tcp 127.0.0.1:1: connect: connection refused (cargoship-test 3136)")
	forbidden := putResponseError(http.StatusForbidden, "AccessDenied")
	const (
		recorded  = "recorded"
		unknown   = "may be stored"
		pending   = "nothing there yet" // #3136: an attempt S3 didn't refuse can still be stored
		notStored = "not stored"
		other     = "another upload's"
	)
	for _, c := range []struct {
		name    string
		sent    manifest.SentObject
		werr    error
		refused bool // S3 refused each attempt of the write, or it sent none
		getter  *deletionManifestGetter
		cancel  bool // the caller's context is cancelled
		want    string
		reads   bool
	}{
		{"the write sent nothing", manifest.SentObject{}, lost, true, &deletionManifestGetter{body: sentObject.Body}, false, notStored, false},
		{"its own check found another upload's manifest", func() manifest.SentObject { s := sentObject; s.Taken = true; return s }(),
			manifest.ErrManifestExists, false, &deletionManifestGetter{body: sentObject.Body}, false, notStored, false},
		{"S3 refused it", sentObject, forbidden, true,
			&deletionManifestGetter{err: errors.New("dial tcp: i/o timeout")}, false, notStored, false},
		// #3138: a store without conditional writes stored nothing.
		{"S3 answered 501", sentObject, putResponseError(http.StatusNotImplemented, "NotImplemented"), true,
			&deletionManifestGetter{err: errors.New("dial tcp: i/o timeout")}, false, notStored, false},
		// A writer that may not read its manifests: a read would be denied,
		// and say "may or may not be stored" of a write that stored nothing.
		{"S3 answered 501, the read would be denied", sentObject, putResponseError(http.StatusNotImplemented, "NotImplemented"), true,
			&deletionManifestGetter{err: putResponseError(http.StatusForbidden, "AccessDenied")}, false, notStored, false},
		{"a 412 is read back", sentObject, putResponseError(http.StatusPreconditionFailed, "PreconditionFailed"), false,
			&deletionManifestGetter{body: sentObject.Body, etag: `"e1933"`}, false, recorded, true},
		{"this version's bytes", sentObject, lost, false, &deletionManifestGetter{body: sentObject.Body, etag: `"e1933"`}, false, recorded, true},
		{"this version's bytes, the caller cancelled", sentObject, context.Canceled, false,
			&deletionManifestGetter{body: sentObject.Body, etag: `"e1933"`}, true, recorded, true},
		{"other bytes", sentObject, lost, false, &deletionManifestGetter{body: []byte("cargoship-test another upload")}, false, other, true},
		{"no object at the key, the write unanswered", sentObject, lost, false, &deletionManifestGetter{err: &types.NoSuchKey{}}, false, pending, true},
		{"no object at the key, a 403 after an unanswered attempt", sentObject, forbidden, false,
			&deletionManifestGetter{err: &types.NoSuchKey{}}, false, pending, true},
		// #3136 review, round 1: a write that sent nothing isn't read back
		// either; a network that dropped before it fails the read too.
		{"nothing sent, the read would fail", sentObject, unsent, true,
			&deletionManifestGetter{err: errors.New("dial tcp: i/o timeout")}, false, notStored, false},
		{"each attempt's dial refused, the read would fail", sentObject, dialFailed, true,
			&deletionManifestGetter{err: errors.New("dial tcp: i/o timeout")}, false, notStored, false},
		// A 409 or a 412 says an object is at the key, or is about to be.
		{"no object at the key after a 409", sentObject, putResponseError(http.StatusConflict, "ConditionalRequestConflict"), false,
			&deletionManifestGetter{err: &types.NoSuchKey{}}, false, pending, true},
		{"the read fails", sentObject, lost, false, &deletionManifestGetter{err: errors.New("dial tcp: i/o timeout")}, false, unknown, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if c.cancel {
				cancel()
			}
			sent := c.sent
			err := settleDeletionOnlyWrite(ctx, c.getter, &sent, c.refused, c.werr)
			if c.reads {
				assert.Equal(t, 1, c.getter.gets, "it reads the key back once")
				assert.Equal(t, sentObject.Key, c.getter.key, "it reads the key the write sent to")
			} else {
				assert.Zero(t, c.getter.gets, "a write that settled it isn't read back")
			}
			var u *pipeline.ManifestUnconfirmedError
			switch c.want {
			case recorded:
				require.NoError(t, err)
				stamp, ok := sent.Stamp()
				require.True(t, ok, "the version recorded has a stamp")
				assert.Equal(t, `"e1933"`, stamp.ETag)
				return
			case unknown:
				require.ErrorAs(t, err, &u)
				assert.Equal(t, sentObject.Key, u.Key)
				assert.ErrorIs(t, err, c.werr)
				assert.Contains(t, err.Error(), "record deletions: ")
				assert.Contains(t, err.Error(), "may or may not be stored")
				assert.Contains(t, err.Error(), "i/o timeout")
				assert.Error(t, u.ReadErr)
				return
			case pending:
				require.ErrorAs(t, err, &u)
				assert.Equal(t, sentObject.Key, u.Key)
				assert.ErrorIs(t, err, c.werr)
				assert.NoError(t, u.ReadErr, "the read found nothing; it didn't fail")
				assert.False(t, manifest.IsNotFound(err), "the version may exist")
				assert.Contains(t, err.Error(), "record deletions: ")
				assert.Contains(t, err.Error(), "may or may not be stored")
				assert.Contains(t, err.Error(), "may yet appear")
				assert.NotContains(t, err.Error(), "no manifest was written")
				return
			}
			require.Error(t, err)
			assert.False(t, errors.As(err, &u), "it says what is stored: %v", err)
			assert.ErrorIs(t, err, c.werr, "it keeps the write's error")
			assert.NotContains(t, err.Error(), "may or may not be stored")
			switch c.want {
			case notStored:
				assert.Contains(t, err.Error(), "record deletions: no manifest was written, so the deletions aren't recorded")
			case other:
				assert.ErrorIs(t, err, manifest.ErrManifestExists)
				assert.Contains(t, err.Error(), "s3://b/"+sentObject.Key)
			}
		})
	}
}
