//go:build integration && unix

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_AParentRewrittenOnAStoreWhoseListingsGiveNoETags pins #2081.
// On a store whose listings give no ETags, as some S3-compatible stores, and
// proxies in front of S3, don't give them, an `upload --incremental` saved a
// snapshot of the version it builds on that held "" for its manifest, and a
// resume compared that with its own listing's "". A rewrite of the parent's
// manifest between the interruption and the resume, as a `dataset prune`
// compaction or a `balance --execute` makes, wasn't seen: the resume
// recorded the version on a manifest nothing judged. The snapshot now holds
// the ETag the upload's HEAD of the manifest gave, and the resume HEADs it
// again: a rewrite of another size or of its size is refused, as one of a
// store that lists ETags is, and an unchanged parent is no rewrite.
func TestResume_AParentRewrittenOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	for i, c := range []struct {
		name    string
		rewrite func(t *testing.T, e *uploadEmulator, v twoVersions, key string)
	}{
		{"unchanged", nil},
		{"rewritten, as a prune compacts it", func(t *testing.T, e *uploadEmulator, v twoVersions, _ string) {
			for _, pc := range parentChanges {
				if strings.Contains(pc.name, "manifest is rewritten") {
					require.NoError(t, pc.act(t, e, v.prefix, v.parent)())
					return
				}
			}
			require.FailNow(t, "no parentChanges row rewrites the manifest")
		}},
		{"rewritten at its size", func(t *testing.T, e *uploadEmulator, _ twoVersions, key string) {
			ctx := context.Background()
			got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err)
			gz, err := io.ReadAll(got.Body)
			require.NoError(t, got.Body.Close())
			require.NoError(t, err)
			// Other bytes of its size: the gzip header's MTIME (bytes 4 to
			// 7) changed. Stored as the manifest is, with its encoding and
			// type.
			put := bytes.Clone(gz)
			require.Greater(t, len(put), 8)
			put[4]++
			_, err = manifest.FromJSONCompressed(put)
			require.NoError(t, err, "still a manifest")
			_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
				Body: bytes.NewReader(put), ContentEncoding: got.ContentEncoding, ContentType: got.ContentType})
			require.NoError(t, err)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-etagless-2081-%d", i))
			rewriteVersion(t, v.src, "v3")
			prev := e.prevManifestFile(t, v.prefix, v.parent)
			key := manifest.UploadKey(v.prefix, v.parent, manifest.ManifestFileNameGZ)
			strip, stripped := newETagStripper2014(t, substrateURL, "/"+e.bucket+"/"+key, "")
			id := e.interruptedUploadCmdVia(t, strip, v.src, v.prefix, "--incremental", "--prev-manifest", prev,
				"--direct-upload=false")
			require.Positive(t, stripped.Load(), "the store's listings gave no ETags")
			snap, err := resume.LoadParentSnapshot(id)
			require.NoError(t, err)
			require.NotNil(t, snap, "the upload saved a snapshot of its parent")
			require.Contains(t, snap.Objects, key)
			require.Empty(t, snap.Objects[key], "the listing gave no ETag of the parent's manifest")
			if c.rewrite != nil {
				c.rewrite(t, e, v, key)
			}
			before := e.keys(t, v.prefix+"/uploads/"+id)

			t.Setenv("AWS_ENDPOINT_URL", strip)
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)
			out, err := runResumeCmd(t, id)
			if c.rewrite == nil {
				require.NoError(t, err, "a listing without ETags is no rewrite: %s", out)
				assert.Contains(t, versionsUnder(t, e, v.prefix), id, "the version is recorded")
				assert.NotContains(t, out, "can't be told from it", "a HEAD tells the manifest unchanged")
				return
			}
			require.Error(t, err, "a resume must not record a version on a parent rewritten since the upload started: %s", out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, v.parent)
			assert.ErrorContains(t, err, "was rewritten")
			assert.NotContains(t, versionsUnder(t, e, v.prefix), id, "no version is recorded")
			assert.ElementsMatch(t, before, e.keys(t, v.prefix+"/uploads/"+id), "nothing is uploaded or deleted")
		})
	}
}
