package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuilder_SetNotBefore pins #3053's second item: a writer records on a
// full version the time a read by date counts the version it replaced from
// (not_before), only when that is later than the version's own time, and
// never lowers it. A resumed version keeps it.
func TestBuilder_SetNotBefore(t *testing.T) {
	b, err := NewBuilder("u", "/s", "b", "p", "r")
	require.NoError(t, err)
	created := b.Build().CreatedAt
	b.SetNotBefore(created.Add(-time.Hour))
	assert.True(t, b.Build().NotBefore.IsZero(), "not when earlier than its own time")
	b.SetNotBefore(created)
	assert.True(t, b.Build().NotBefore.IsZero(), "nor when the same")
	later := created.Add(48 * time.Hour)
	b.SetNotBefore(later)
	assert.True(t, b.Build().NotBefore.Equal(later), "when later")
	assert.Equal(t, time.UTC, b.Build().NotBefore.Location())
	b.SetNotBefore(created.Add(24 * time.Hour))
	assert.True(t, b.Build().NotBefore.Equal(later), "never lowered")
	assert.True(t, b.Build().NewestCreatedAt().Equal(later), "a read counts it from then")

	resumed, err := NewBuilderFromExisting(b.Build())
	require.NoError(t, err)
	assert.True(t, resumed.Build().NotBefore.Equal(later), "a resumed version keeps it")
}

// TestLineTime pins the time a writer records as a full version's
// not_before (#3053): the newest time of the version it replaced and of the
// versions that one continues, through a full version to the one it
// replaced, as EffectiveTimes counts it over the versions stored.
func TestLineTime(t *testing.T) {
	day := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return v
	}
	v1 := &Manifest{UploadID: "v1", CreatedAt: day("2026-03-12T00:00:00Z")}
	v2 := &Manifest{UploadID: "v2", ReplacesManifestID: "v1", CreatedAt: day("2000-01-01T00:00:00Z")}
	v3 := &Manifest{UploadID: "v3", PreviousManifestID: "v2", CreatedAt: day("2000-01-02T00:00:00Z"),
		NotBefore: day("2000-01-03T00:00:00Z")}
	stored := map[string]*Manifest{"v1": v1, "v2": v2, "v3": v3}
	reads := 0
	fetch := func(_ context.Context, id string) (*Manifest, error) {
		reads++
		if m, ok := stored[id]; ok {
			return m, nil
		}
		return nil, &types.NoSuchKey{}
	}
	at, err := LineTime(context.Background(), v3, fetch)
	require.NoError(t, err)
	assert.Equal(t, day("2026-03-12T00:00:00Z"), at, "v1's, through v2, the full version that replaced it")
	assert.Equal(t, 2, reads)
	assert.Equal(t, EffectiveTimes([]*Manifest{v1, v2, v3})(v3), at, "as a read counts it")

	delete(stored, "v1")
	at, err = LineTime(context.Background(), v3, fetch)
	require.NoError(t, err, "a version not stored ends the line, as it does for a read")
	assert.Equal(t, day("2000-01-03T00:00:00Z"), at, "v3's not_before")

	boom := errors.New("access denied")
	at, err = LineTime(context.Background(), v3, func(context.Context, string) (*Manifest, error) { return nil, boom })
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "read upload v2, a version upload v3 continues")
	assert.Equal(t, day("2000-01-03T00:00:00Z"), at, "the time of the versions read, a lower bound")

	// The #3089 review, round 4: a refused read where a release before
	// v0.44.0 stored a version unwraps to the not-found of the current
	// location, though the version may be stored there: the lower bound.
	refused := &RootedReadRefusedError{NotFound: fmt.Errorf("failed to download manifest from S3: %w",
		&types.NoSuchKey{}), Bucket: "b", Prefix: "p", UploadID: "v2", Err: boom}
	at, err = LineTime(context.Background(), v3, func(context.Context, string) (*Manifest, error) { return nil, refused })
	require.ErrorAs(t, err, new(*RootedReadRefusedError), "not taken for a version not stored")
	assert.Equal(t, day("2000-01-03T00:00:00Z"), at, "the time of the versions read, a lower bound")

	v1.ReplacesManifestID, stored["v1"] = "v3", v1 // a loop, which a read counts once
	at, err = LineTime(context.Background(), v3, fetch)
	require.NoError(t, err)
	assert.Equal(t, day("2026-03-12T00:00:00Z"), at)
}

// refusingS3 is an *s3.Client that answers each GetObject from objects, by
// the exact key, and refuses a key it doesn't hold, as S3 answers a role
// without s3:ListBucket, without a request.
func refusingS3(objects map[string][]byte) *s3.Client {
	serve := middleware.InitializeMiddlewareFunc("refusing-s3-3053", func(_ context.Context, in middleware.InitializeInput,
		_ middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		get, ok := in.Parameters.(*s3.GetObjectInput)
		if !ok {
			return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("refusingS3 answers GetObject only, not %T", in.Parameters)
		}
		body, ok := objects[aws.ToString(get.Key)]
		if !ok {
			return middleware.InitializeOutput{}, middleware.Metadata{}, &smithy.GenericAPIError{Code: "AccessDenied",
				Message: "Access Denied"}
		}
		return middleware.InitializeOutput{Result: &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)),
			ContentLength: aws.Int64(int64(len(body)))}}, middleware.Metadata{}, nil
	})
	return s3.New(s3.Options{Region: "us-east-1"}, func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error { return st.Initialize.Add(serve, middleware.Before) })
	})
}

// TestDownloadFromS3WithOptions_PastRefusals pins the read the time a full
// version records takes (#3053, the #3089 review, round 4): S3 refuses a
// role without s3:ListBucket each key that isn't there, the encrypted
// names a plaintext manifest has none at included, so a read that stops at
// the first refusal never reaches a manifest stored where a release before
// v0.44.0 stored it. PastRefusals reads past them; a manifest found nowhere
// is the refusal; a plaintext one that records encryption is still refused.
func TestDownloadFromS3WithOptions_PastRefusals(t *testing.T) {
	const id = "20261230-3053"
	gz := func(prefix string, sealed bool) []byte {
		t.Helper()
		m := &Manifest{Version: "2.2", UploadID: id, Bucket: "b", Prefix: prefix, SourcePath: "/data"}
		if sealed {
			m.Encryption = &EncryptionMetadata{ManifestEncrypted: true}
		}
		data, err := m.ToJSON()
		require.NoError(t, err)
		out, err := gzipBytes(data)
		require.NoError(t, err)
		return out
	}
	current := UploadKey("x", id, ManifestFileNameGZ)
	rooted := "/x/uploads/" + id + "/" + ManifestFileNameGZ
	read := func(objects map[string][]byte, past bool) (*Manifest, ManifestSource, error) {
		return DownloadFromS3WithOptions(context.Background(), refusingS3(objects), nil, "b", "x", id,
			DownloadOptions{RootedLocation: true, PastRefusals: past})
	}

	_, _, err := read(map[string][]byte{rooted: gz("/x", false)}, false)
	require.Error(t, err, "without it, the refusal of the first encrypted name stops the read")
	assert.True(t, IsAccessDenied(err), "%v", err)

	m, src, err := read(map[string][]byte{rooted: gz("/x", false)}, true)
	require.NoError(t, err)
	assert.Equal(t, "/x", m.Prefix)
	assert.Equal(t, ManifestSource{Bucket: "b", Key: rooted, Rooted: true}, src)

	m, src, err = read(map[string][]byte{current: gz("x", false)}, true)
	require.NoError(t, err)
	assert.Equal(t, "x", m.Prefix)
	assert.Equal(t, ManifestSource{Bucket: "b", Key: current}, src)

	_, _, err = read(nil, true)
	require.Error(t, err)
	var refused *RootedReadRefusedError
	require.ErrorAs(t, err, &refused, "stored nowhere it may be read: the refusal")
	assert.True(t, IsAccessDenied(refused.NotFound), "the refusal at the current location: %v", refused.NotFound)

	_, _, err = read(map[string][]byte{current: gz("x", true)}, true)
	require.ErrorIs(t, err, ErrManifestDowngrade)
	assert.Contains(t, err.Error(), "has no encrypted manifest S3 lets this role read")
}
