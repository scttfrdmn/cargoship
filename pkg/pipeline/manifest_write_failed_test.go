package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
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
)

// manifestGetter answers GetObject with body, or with err.
type manifestGetter struct {
	body []byte
	err  error
	gets int
	key  string
}

func (g *manifestGetter) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	g.gets++
	g.key = aws.ToString(in.Key)
	if g.err != nil {
		return nil, g.err
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(g.body))}, nil
}

var sentManifest = manifest.SentObject{Bucket: "b", Key: "p/uploads/u/manifest.json.gz", Body: []byte("cargoship-test #1622 manifest")}

// TestFinalManifestStored pins #1622's read-back: what is at the final
// manifest's key after its write failed, through any client that can
// GetObject, not only *s3.Client.
func TestFinalManifestStored(t *testing.T) {
	for _, c := range []struct {
		name   string
		client any
		sent   manifest.SentObject
		want   storedManifest
		errMsg string
	}{
		{"the write sent nothing", &manifestGetter{}, manifest.SentObject{}, storedNone, ""},
		{"this run's bytes", &manifestGetter{body: sentManifest.Body}, sentManifest, storedOurs, ""},
		{"other bytes", &manifestGetter{body: []byte("cargoship-test another upload")}, sentManifest, storedOther, ""},
		{"this run's bytes and more", &manifestGetter{body: append(append([]byte(nil), sentManifest.Body...), 'x')}, sentManifest, storedOther, ""},
		{"no object at the key", &manifestGetter{err: &types.NoSuchKey{}}, sentManifest, storedNone, ""},
		{"the read fails", &manifestGetter{err: errors.New("dial tcp: i/o timeout")}, sentManifest, storedUnknown, "i/o timeout"},
		{"a client that can't read", struct{}{}, sentManifest, storedUnknown, "can't read it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{S3Client: c.client}}
			sent := c.sent
			got, err := p.finalManifestStored(context.Background(), &sent)
			assert.Equal(t, c.want, got)
			if c.errMsg == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.errMsg)
			}
			if g, ok := c.client.(*manifestGetter); ok && c.sent.Key != "" {
				assert.Equal(t, c.sent.Key, g.key, "it reads the key the write sent to")
			}
		})
	}
}

// TestManifestWriteFailed pins #1622's outcomes: a final manifest write that
// failed completes the upload when the manifest stored is this run's,
// interrupts it (keeping everything) when that can't be told, and fails it
// otherwise, keeping another upload's objects (#1436).
//
// #3136: nothing at the key fails it only when S3 refused each attempt of
// the write (refused). An attempt it didn't refuse can still be stored, so
// the run is interrupted, as when the key can't be read.
func TestManifestWriteFailed(t *testing.T) {
	lost := errors.New("read tcp: connection reset by peer")
	dialRefusedErr := errors.New("request send failed: dial tcp 127.0.0.1:1: connect: connection refused")
	exists := func(cause error) error {
		return fmt.Errorf("%w: s3://b/k: %w", manifest.ErrManifestExists, cause)
	}
	for _, c := range []struct {
		name            string
		writeErr        error
		refused         bool // S3 refused each attempt of the write (WriteAttempts.RefusedEach)
		taken           bool // the write compared the object at the key and found another upload's
		getter          *manifestGetter
		cancelled       bool
		noRead          bool
		wantSuccess     bool
		wantInterrupted bool
		wantTaken       bool
		wantPending     bool // the read found nothing, but the write may yet be stored
		wantMayLand     bool // a cancelled write that may yet be stored (#3160)
	}{
		{name: "stored and ours", getter: &manifestGetter{body: sentManifest.Body}, wantSuccess: true},
		{name: "can't be told", getter: &manifestGetter{err: errors.New("i/o timeout")}, wantInterrupted: true},
		{name: "unanswered, nothing there yet", getter: &manifestGetter{err: &types.NoSuchKey{}}, wantInterrupted: true, wantPending: true},
		// Each attempt stored nothing: none can be stored later, so the key
		// isn't read. A write that sent nothing is one, as when it failed
		// before its first, and so is one each of whose dials was refused
		// (#3136 review, round 1), when a read would fail too.
		{name: "sent nothing", refused: true, getter: &manifestGetter{err: &types.NoSuchKey{}}, noRead: true},
		{name: "each dial refused, a read would fail", writeErr: dialRefusedErr, refused: true, getter: &manifestGetter{err: dialRefusedErr}, noRead: true},
		{name: "another upload's", getter: &manifestGetter{body: []byte("cargoship-test other")}, wantTaken: true},
		{name: "cancelled, stored and ours", getter: &manifestGetter{body: sentManifest.Body}, cancelled: true, wantSuccess: true},
		// #3160: a cancelled write S3 didn't refuse may yet be stored, read
		// back or not, and says so.
		{name: "cancelled, not stored yet", getter: &manifestGetter{err: &types.NoSuchKey{}}, cancelled: true, wantInterrupted: true, wantPending: true, wantMayLand: true},
		{name: "cancelled, can't be told", getter: &manifestGetter{err: errors.New("i/o timeout")}, cancelled: true, wantInterrupted: true, wantMayLand: true},
		{name: "cancelled, sent nothing", refused: true, getter: &manifestGetter{err: &types.NoSuchKey{}}, cancelled: true, noRead: true, wantInterrupted: true},
		// A 4xx is S3 refusing the write: nothing was stored, so it isn't read
		// back, though a read would say this run's bytes are there.
		{name: "refused, 403", writeErr: responseError(http.StatusForbidden, "AccessDenied"), refused: true, getter: &manifestGetter{body: sentManifest.Body}, noRead: true},
		{name: "refused, 400", writeErr: responseError(http.StatusBadRequest, "KMS.DisabledException"), refused: true, getter: &manifestGetter{err: errors.New("i/o timeout")}, noRead: true},
		{name: "refused, cancelled", writeErr: responseError(http.StatusForbidden, "AccessDenied"), refused: true, getter: &manifestGetter{body: sentManifest.Body}, cancelled: true, noRead: true, wantInterrupted: true},
		// #3138: a store without conditional writes answers 501, and stores nothing.
		{name: "refused, 501", writeErr: responseError(http.StatusNotImplemented, "NotImplemented"), refused: true, getter: &manifestGetter{body: sentManifest.Body}, noRead: true},
		// #3136: a 403 after an attempt S3 didn't refuse is read back, and
		// nothing there yet doesn't settle it.
		{name: "403 after an unanswered attempt, stored", writeErr: responseError(http.StatusForbidden, "AccessDenied"), getter: &manifestGetter{body: sentManifest.Body}, wantSuccess: true},
		{name: "403 after an unanswered attempt, nothing there yet", writeErr: responseError(http.StatusForbidden, "AccessDenied"), getter: &manifestGetter{err: &types.NoSuchKey{}}, wantInterrupted: true, wantPending: true},
		// The write read the key back already and found another upload's.
		{name: "taken, compared by the write", writeErr: exists(responseError(http.StatusPreconditionFailed, "PreconditionFailed")), taken: true, getter: &manifestGetter{err: errors.New("i/o timeout")}, noRead: true, wantTaken: true},
		// A 412 the write couldn't compare, a 409 and a 5xx can follow an
		// attempt that stored it.
		{name: "412, the write's read-back failed", writeErr: exists(responseError(http.StatusPreconditionFailed, "PreconditionFailed")), getter: &manifestGetter{body: sentManifest.Body}, wantSuccess: true},
		{name: "409", writeErr: exists(responseError(http.StatusConflict, "ConditionalRequestConflict")), getter: &manifestGetter{body: sentManifest.Body}, wantSuccess: true},
		// #3136 review, round 1: and nothing there yet doesn't settle them.
		{name: "409, nothing there yet", writeErr: exists(responseError(http.StatusConflict, "ConditionalRequestConflict")), getter: &manifestGetter{err: &types.NoSuchKey{}}, wantInterrupted: true, wantPending: true},
		{name: "412, nothing there yet", writeErr: exists(responseError(http.StatusPreconditionFailed, "PreconditionFailed")), getter: &manifestGetter{err: &types.NoSuchKey{}}, wantInterrupted: true, wantPending: true},
		{name: "503", writeErr: responseError(http.StatusServiceUnavailable, "SlowDown"), getter: &manifestGetter{body: sentManifest.Body}, wantSuccess: true},
		{name: "500, nothing there yet", writeErr: responseError(http.StatusInternalServerError, "InternalError"), getter: &manifestGetter{err: &types.NoSuchKey{}}, wantInterrupted: true, wantPending: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{S3Client: c.getter, S3Bucket: "b", UploadID: "u", Quiet: true}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if c.cancelled {
				cancel()
			}
			result := &Result{Success: true}
			sent := sentManifest
			sent.Taken = c.taken
			writeErr := c.writeErr
			if writeErr == nil {
				writeErr = lost
			}
			stderr := captureStderr(t, func() { p.manifestWriteFailed(ctx, result, &sent, c.refused, writeErr) })
			// A run that failed says so on stderr. An unconfirmed one prints
			// nothing: the CLI reports it, with what to run next.
			if c.wantSuccess || c.wantInterrupted {
				assert.Empty(t, stderr)
			} else {
				assert.Contains(t, stderr, "Error: the final manifest wasn't written")
			}

			if c.noRead {
				assert.Zero(t, c.getter.gets, "the write's error settles it; the key isn't read again")
			} else {
				assert.Equal(t, 1, c.getter.gets, "the key is read back, on a context the cancel didn't reach")
			}
			assert.Equal(t, c.wantSuccess, result.Success, "errors: %v", result.Errors)
			assert.Equal(t, c.wantInterrupted, result.Interrupted)
			assert.Equal(t, c.wantTaken, p.uploadIDTaken)
			if c.wantSuccess {
				assert.Empty(t, result.Errors)
				return
			}
			require.Len(t, result.Errors, 1)
			assert.ErrorIs(t, result.Errors[0], writeErr)
			var unconfirmed *ManifestUnconfirmedError
			assert.Equal(t, c.wantInterrupted && !c.cancelled, errors.As(result.Errors[0], &unconfirmed),
				"only a manifest that can't be told is unconfirmed: %v", result.Errors[0])
			if unconfirmed != nil {
				// #3136: a read that found nothing isn't a failed read.
				assert.Equal(t, c.wantPending, unconfirmed.ReadErr == nil, "read error: %v", unconfirmed.ReadErr)
				assert.Equal(t, c.wantPending, strings.Contains(result.Errors[0].Error(), "may yet appear"))
			}
			var mayLand *ManifestWriteInterruptedError
			assert.Equal(t, c.wantMayLand, errors.As(result.Errors[0], &mayLand),
				"only a cancelled write that may yet be stored says so: %v", result.Errors[0])
			if mayLand != nil {
				assert.Equal(t, "b", mayLand.Bucket)
				assert.Equal(t, sent.Key, mayLand.Key)
				// #3182: recorded as a write that may be stored, by what it
				// sent, so a cycle's next one can look for it.
				u := mayLand.Unconfirmed()
				assert.Equal(t, sent.Expected(), u.Sent)
				assert.NotEmpty(t, u.Sent.Key)
				assert.Equal(t, c.wantPending, u.ReadErr == nil, "read error: %v", u.ReadErr)
				assert.Same(t, writeErr, u.WriteErr)
			}
			if c.cancelled {
				assert.ErrorContains(t, result.Errors[0], "upload interrupted while writing the final manifest")
			}
			if c.wantTaken {
				assert.ErrorIs(t, result.Errors[0], manifest.ErrManifestExists)
			}
		})
	}
}

// responseError is the error an S3 call returns when S3 answers status with an
// error code.
func responseError(status int, code string) error {
	return &smithy.OperationError{ServiceID: "S3", OperationName: "PutObject", Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: "cargoship-test"},
		},
	}}
}

// TestWriteRefused: a 4xx other than 412 and 409 is S3 refusing a write; no
// other error is.
func TestWriteRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"a transport error", errors.New("read tcp: connection reset by peer"), false},
		{"400", responseError(http.StatusBadRequest, "EntityTooLarge"), true},
		{"403", responseError(http.StatusForbidden, "AccessDenied"), true},
		{"404", responseError(http.StatusNotFound, "NoSuchBucket"), true},
		{"403, wrapped", fmt.Errorf("upload manifest: %w", responseError(http.StatusForbidden, "AccessDenied")), true},
		{"409", responseError(http.StatusConflict, "ConditionalRequestConflict"), false},
		{"412", responseError(http.StatusPreconditionFailed, "PreconditionFailed"), false},
		{"301", responseError(http.StatusMovedPermanently, "PermanentRedirect"), false},
		{"500", responseError(http.StatusInternalServerError, "InternalError"), false},
		{"501, a conditional write the store doesn't implement (#3138)", responseError(http.StatusNotImplemented, "NotImplemented"), true},
		{"501, wrapped", fmt.Errorf("conditional writes unsupported: %w", responseError(http.StatusNotImplemented, "NotImplemented")), true},
		{"502", responseError(http.StatusBadGateway, "BadGateway"), false},
		{"503", responseError(http.StatusServiceUnavailable, "SlowDown"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, WriteRefused(c.err))
		})
	}
}

// TestManifestUnconfirmedError: the error says the manifest may be stored and
// that nothing was deleted, and wraps both causes.
func TestManifestUnconfirmedError(t *testing.T) {
	werr, rerr := errors.New("write failed"), errors.New("read failed")
	err := &ManifestUnconfirmedError{Bucket: "b", Key: "k", WriteErr: werr, ReadErr: rerr}
	assert.Contains(t, err.Error(), "s3://b/k may or may not be stored")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.NotContains(t, err.Error(), "rerun", "each caller says how to rerun")
	assert.ErrorIs(t, err, werr)
	assert.ErrorIs(t, err, rerr)

	// #3136: a read that found nothing, while an attempt S3 didn't refuse
	// can still be stored, says the manifest may yet appear, and wraps no
	// read error, so no caller takes the upload for one that isn't there.
	pending := &ManifestUnconfirmedError{Bucket: "b", Key: "k", WriteErr: werr}
	assert.Contains(t, pending.Error(), "s3://b/k may or may not be stored")
	assert.Contains(t, pending.Error(), "found nothing there")
	assert.Contains(t, pending.Error(), "may yet appear")
	assert.Contains(t, pending.Error(), "Nothing was deleted")
	assert.NotContains(t, pending.Error(), "<nil>")
	assert.ErrorIs(t, pending, werr)
	assert.Equal(t, []error{werr}, pending.Unwrap())
	assert.False(t, manifest.IsNotFound(pending))
}
