//go:build integration

package manifest

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDownloadFromS3WithOptions_RootedLocation pins the manifest read of
// #2132. A release before v0.44.0 stored an upload to s3://b//x under
// /x/uploads/<id>/, where no read looked, so no command could read it. A read
// with RootedLocation looks there last, by any spelling of the prefix, and
// says it read there. Without the option, as every writer and lister reads,
// nothing looks there.
func TestDownloadFromS3WithOptions_RootedLocation(t *testing.T) {
	ctx := context.Background()
	const id = "20261209-2132"
	rooted := "/x/uploads/" + id + "/" + ManifestFileNameGZ
	put := func(t *testing.T, client *s3.Client, bucket, key, prefix, source string) {
		t.Helper()
		m := &Manifest{Version: "2.2", UploadID: id, Bucket: bucket, Prefix: prefix, SourcePath: source}
		data, err := m.ToJSON()
		require.NoError(t, err)
		gz, err := gzipBytes(data)
		require.NoError(t, err)
		_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(gz)})
		require.NoError(t, err)
	}

	t.Run("read there, by any spelling of the prefix", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		put(t, client, bucket, rooted, "/x", "/rooted")

		_, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "without the option nothing looks there: %v", err)

		for _, prefix := range []string{"x", "/x", "x/"} {
			m, src, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{RootedLocation: true})
			require.NoError(t, err, prefix)
			assert.Equal(t, "/rooted", m.SourcePath, prefix)
			assert.False(t, src.Stored.IsZero(), "the read dates the object (#2397)")
			src.Stored = time.Time{}
			assert.Equal(t, ManifestSource{Bucket: bucket, Key: rooted, Rooted: true}, src, prefix)
		}
	})

	// The current location first: TestDownloadFromS3WithOptions_TheCurrentLocationFirst,
	// in memory, since the emulator held one body for "/x/k" and "x/k" before
	// v0.136.0 (#2142).

	t.Run("none there either", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		_, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "%v", err)
		assert.NotContains(t, err.Error(), "refused")
	})

	// S3 refuses a read of a key outside the caller's policy, and of a
	// missing key without s3:ListBucket. The read then fails as it did
	// before the option, as a not-found, and names the refusal.
	t.Run("a refusal there is the not-found, named", func(t *testing.T) {
		bucket, client := newPrefixKeysBucket(t)
		put(t, client, bucket, rooted, "/x", "/rooted")
		denied := s3.New(client.Options(), func(o *s3.Options) { o.APIOptions = append(o.APIOptions, denyRootedGets2132) })

		_, _, err := DownloadFromS3WithOptions(ctx, denied, nil, bucket, "x", id, DownloadOptions{RootedLocation: true})
		require.Error(t, err)
		assert.True(t, isNotFound(err), "%v", err)
		assert.False(t, isAccessDenied(err), "%v", err)
		// #2529 review, M1: a role whose policy covers only x/* gets this
		// for every manifest missing at x/, so it says "may". #2545: and
		// for the one a sync before v0.44.0 stored under /x//uploads/.
		assert.Contains(t, err.Error(), "S3 refused the reads of s3://"+bucket+"//x/uploads/"+id+"/ and s3://"+bucket+
			"//x//uploads/"+id+"/, where it may be, as a release before v0.44.0 stored an upload to s3://"+bucket+"//x at "+
			"the first, and a sync before v0.44.0 stored one to s3://"+bucket+"//x/ at the second: ")
		assert.Contains(t, err.Error(), "AccessDenied")
	})

	// #2529 review, I1: a release before v0.44.0 stored there a manifest
	// that records "/x". One that records another prefix was moved or written
	// there by hand, and the readers' judgment of a version held rooted looks
	// at the prefix it records, not where it was read: a writer built on it,
	// and a restore read it. It is refused, and isn't taken for a not-found.
	t.Run("one that records another prefix is refused", func(t *testing.T) {
		for _, recorded := range []string{"x", "/y", "", "/x/"} {
			bucket, client := newPrefixKeysBucket(t)
			put(t, client, bucket, rooted, recorded, "/planted")
			for _, prefix := range []string{"x", "/x"} {
				m, _, err := DownloadFromS3WithOptions(ctx, client, nil, bucket, prefix, id, DownloadOptions{RootedLocation: true})
				require.Error(t, err, "%q read under %q", recorded, prefix)
				assert.Nil(t, m)
				assert.False(t, isNotFound(err), "%v", err)
				assert.Contains(t, err.Error(), fmt.Sprintf("the manifest of upload %s at s3://%s/%s records the prefix %q, "+
					"which no release stored there", id, bucket, rooted, recorded))
			}
		}
	})
}

// TestDownloads_MarkAMovedManifest pins H1 of the #2139 review of 374d890b.
// Only the manifest object HeldRooted was given read its keys where a moved
// manifest's objects are, so one read afresh resolved them under
// /x/uploads/<id>/, and a check of the version's own root skipped them all.
// Each read of a manifest from S3 decides it now. One that records "/x" with
// nothing under /x/uploads/<id>/ resolves its keys under x. One with an
// object there resolves them under /x, as before. A versioned bucket, which
// the emulator needed before v0.136.0 so a LIST of /x/… doesn't find x/…
// (#2142).
func TestDownloads_MarkAMovedManifest(t *testing.T) {
	ctx := context.Background()
	const id = "20261209-2132"
	const chunk = "uploads/" + id + "/shard-0/chunk-0.tar.zst"
	for _, r := range []struct {
		name, object string // the read, and the manifest object it reads
		read         func(c *s3.Client, bucket string) (*Manifest, error)
	}{
		{"DownloadFromS3", ManifestFileNameGZ, func(c *s3.Client, bucket string) (*Manifest, error) {
			return DownloadFromS3(ctx, c, bucket, "x", id)
		}},
		{"DownloadFromS3WithOptions", ManifestFileNameGZ, func(c *s3.Client, bucket string) (*Manifest, error) {
			m, _, err := DownloadFromS3WithOptions(ctx, c, nil, bucket, "x", id, DownloadOptions{})
			return m, err
		}},
		{"DownloadPlaintextWithOptions", ManifestFileNameGZ, func(c *s3.Client, bucket string) (*Manifest, error) {
			m, _, err := DownloadPlaintextWithOptions(ctx, c, bucket, "x", id, DownloadOptions{})
			return m, err
		}},
		{"DownloadPartialManifestFromS3", PartialManifestFileNameGZ, func(c *s3.Client, bucket string) (*Manifest, error) {
			return DownloadPartialManifestFromS3(ctx, c, bucket, "x", id)
		}},
		{"ListAllManifests", ManifestFileNameGZ, func(c *s3.Client, bucket string) (*Manifest, error) {
			ms, err := ListAllManifests(ctx, c, bucket, "x")
			if err != nil || len(ms) != 1 {
				return nil, fmt.Errorf("listed %d manifests: %v", len(ms), err)
			}
			return ms[0], nil
		}},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, held %v", r.name, held), func(t *testing.T) {
				bucket, client := newPrefixKeysBucket(t)
				_, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
					VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
				require.NoError(t, err)
				put := func(key string, body []byte) {
					_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
						Body: bytes.NewReader(body)})
					require.NoError(t, err)
				}
				m := &Manifest{Version: "2.2", UploadID: id, Bucket: bucket, Prefix: "/x", SourcePath: "/src", TotalChunks: 1,
					Chunks: []ChunkEntry{{ID: 0, S3Key: chunk}}}
				data, err := m.ToJSON()
				require.NoError(t, err)
				gz, err := gzipBytes(data)
				require.NoError(t, err)
				put("x/uploads/"+id+"/"+r.object, gz)
				want := "x/" + chunk
				if held {
					put("/x/"+chunk, []byte("chunk"))
					want = "/x/" + chunk
				} else {
					put("x/"+chunk, []byte("chunk"))
				}

				got, err := r.read(client, bucket)
				require.NoError(t, err)
				assert.Equal(t, want, NewObjectKeys(got, "x").Key(chunk))
			})
		}
	}
}

// denyRootedGets2132 answers AccessDenied to a GetObject of a key with a
// leading slash, as S3 answers one outside the caller's policy.
func denyRootedGets2132(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("deny-rooted-gets-2132",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			if get, ok := in.Parameters.(*s3.GetObjectInput); ok && strings.HasPrefix(aws.ToString(get.Key), "/") {
				return middleware.InitializeOutput{}, middleware.Metadata{}, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
			}
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
}
