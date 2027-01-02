//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// stoppedETags2111 is base on a store that reports ETags until stopped is
// set, and from then on lists none, as when a proxy that drops them is put
// in front of S3 (#2111 item 4). With reads, no HEAD or read of an object
// gives one from then on either.
func stoppedETags2111(base *s3.Client, stopped *atomic.Bool, reads bool) *s3.Client {
	drop := middleware.InitializeMiddlewareFunc("stoppedETags2111", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if err != nil || !stopped.Load() {
			return out, md, err
		}
		switch o := out.Result.(type) {
		case *s3.ListObjectsV2Output:
			for i := range o.Contents {
				o.Contents[i].ETag = nil
			}
		case *s3.HeadObjectOutput:
			if reads {
				o.ETag = nil
			}
		case *s3.GetObjectOutput:
			if reads {
				o.ETag = nil
			}
		}
		return out, md, err
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(drop, middleware.After)
		})
	})
}

// stoppedReporting2111 is the clause of the refusal of a version on a store
// that stopped reporting ETags since the snapshot of it was taken (#2111).
const stoppedReporting2111 = "the store reports no ETags now"

// TestParent_OnAStoreThatStopsReportingETags pins #2111 item 4. The
// snapshot of the version an `upload --incremental` builds on was taken on
// a store that lists ETags, and the store lists none by the check at the
// write, or by a resume of the upload, as when a proxy that drops them is
// put in front of S3. Every object the snapshot holds was then listed with
// "", which compare took for a rewrite of each, so the version was refused
// as one a `dataset prune` compacted, though nothing was rewritten, and a
// resume was refused so every run. A final manifest is read again by a HEAD
// now: the ETag held is it unchanged, and the data objects are judged as a
// listing that gives no ETags lists them. A HEAD that gives none either
// can't show it unchanged, and the refusal says the store stopped reporting
// them.
func TestParent_OnAStoreThatStopsReportingETags(t *testing.T) {
	type rewrite int
	const (
		none rewrite = iota
		otherSize
		sameSize
	)
	for _, c := range []struct {
		name    string
		reads   bool // no HEAD or read gives an ETag either
		resumed bool // the stop is seen by a resume of the upload
		write   rewrite
		refused string // "" when the version isn't refused
	}{
		{name: "the listing stops, unchanged"},
		{name: "the listing stops, rewritten at its size", write: sameSize, refused: "was rewritten"},
		{name: "the listing stops, rewritten at another size", write: otherSize, refused: "was rewritten"},
		{name: "every read stops, unchanged", reads: true, refused: stoppedReporting2111},
		{name: "every read stops, rewritten at its size", reads: true, write: sameSize, refused: stoppedReporting2111},
		{name: "a resume, the listing stops, unchanged", resumed: true},
		{name: "a resume, the listing stops, rewritten at its size", resumed: true, write: sameSize,
			refused: "was rewritten"},
		{name: "a resume, every read stops, unchanged", resumed: true, reads: true, refused: stoppedReporting2111},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix, id, key, _ := etaglessParent2081(t, e, true, false)
			var stopped atomic.Bool
			client := stoppedETags2111(e.s3, &stopped, c.reads)
			var warn bytes.Buffer
			p, err := incrementalParent(ctx, &warn, client, e.bucket, prefix, id, parentRole{})
			require.NoError(t, err, warn.String())
			require.NotNil(t, p, warn.String())
			require.NotEmpty(t, p.objects[key], "the snapshot's listing gave the manifest's ETag")
			local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
			require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local,
				storedVersion(store, id, false)), warn.String())
			if c.resumed {
				saveParentSnapshot(&warn, resumed2111, p, "")
				t.Cleanup(func() { _ = resume.DeleteParentSnapshotNoting(resumed2111, io.Discard) })
			}
			if c.write != none {
				rewrite2081(t, e, prefix, id, key, c.write == sameSize)
			}
			stopped.Store(true)
			if c.resumed {
				mixed := false
				state := &resume.UploadState{UploadID: resumed2111, Bucket: e.bucket, Prefix: prefix,
					Settings: &resume.UploadSettings{PreviousUploadID: id, AllowMixedRoots: &mixed}}
				p, err = resumedParent(ctx, &warn, client, nil, state, nil)
				if c.refused == "" {
					require.NoError(t, err, warn.String())
					require.NotNil(t, p)
					require.NoError(t, p.verify(ctx), "nor at the write")
					return
				}
			} else {
				err = p.verify(ctx)
				if c.refused == "" {
					require.NoError(t, err)
					return
				}
			}
			require.Error(t, err)
			t.Log(err)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, c.refused)
			if c.refused == stoppedReporting2111 {
				assert.NotContains(t, err.Error(), "was rewritten", "nothing shows a rewrite")
				assert.ErrorContains(t, err, key, "it names the manifest")
				assert.ErrorContains(t, err, "has to pass them on")
			}
		})
	}
}
