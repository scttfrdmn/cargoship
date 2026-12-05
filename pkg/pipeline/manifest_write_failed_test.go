package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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
func TestManifestWriteFailed(t *testing.T) {
	writeErr := errors.New("read tcp: connection reset by peer")
	for _, c := range []struct {
		name            string
		getter          *manifestGetter
		cancelled       bool
		wantSuccess     bool
		wantInterrupted bool
		wantTaken       bool
	}{
		{name: "stored and ours", getter: &manifestGetter{body: sentManifest.Body}, wantSuccess: true},
		{name: "can't be told", getter: &manifestGetter{err: errors.New("i/o timeout")}, wantInterrupted: true},
		{name: "not stored", getter: &manifestGetter{err: &types.NoSuchKey{}}},
		{name: "another upload's", getter: &manifestGetter{body: []byte("cargoship-test other")}, wantTaken: true},
		{name: "cancelled, stored and ours", getter: &manifestGetter{body: sentManifest.Body}, cancelled: true, wantSuccess: true},
		{name: "cancelled, not stored", getter: &manifestGetter{err: &types.NoSuchKey{}}, cancelled: true, wantInterrupted: true},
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
			p.manifestWriteFailed(ctx, result, &sent, writeErr)

			assert.Equal(t, 1, c.getter.gets, "the key is read back, on a context the cancel didn't reach")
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
			if c.wantTaken {
				assert.ErrorIs(t, result.Errors[0], manifest.ErrManifestExists)
			}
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
	assert.ErrorIs(t, err, werr)
	assert.ErrorIs(t, err, rerr)
}
