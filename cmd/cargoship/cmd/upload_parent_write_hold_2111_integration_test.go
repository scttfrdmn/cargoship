//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// resumed2111 is the ID of the interrupted upload whose resume, with no
// snapshot of the version it builds on saved, the #2111 pins take one by.
const resumed2111 = "20261209-2111211121112111"

// unreadManifests2111 is client as a role that may HEAD the manifest objects
// of version id under prefix, but not read them, sees S3.
func unreadManifests2111(client *s3.Client, prefix, id string) *s3.Client {
	manifests := manifest.ManifestObjectKeys(prefix, id)
	return withS3Middleware(client, func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if _, get := in.Parameters.(*s3.GetObjectInput); get && slices.Contains(manifests, requestKey(in)) {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
}

// TestIncrementalParent_AReadDeniedRoleHoldsItsManifestAtTheWrite pins
// #2111 item 2. An `upload --incremental` whose role may not read the
// manifest of the version it builds on checks that version's data objects
// against the --prev-manifest file, and on a store whose listings give no
// ETags, its snapshot holds the manifest with "". Nothing else of it was
// held: no HEAD's ETag, nor, where the HEAD is denied too, its size or the
// time it was listed as last modified, which the check at the write compares
// (sizeHeadless, modifiedHeadless). A manifest written over it while the
// upload ran was listed with "" again, and the new version was recorded on
// it. A resume of the upload took the size and the time from its saved
// snapshot (#2101); a resume that has none, and no --prev-manifest file,
// took one as the upload does, and held nothing either.
func TestIncrementalParent_AReadDeniedRoleHoldsItsManifestAtTheWrite(t *testing.T) {
	type rewrite int
	const (
		none rewrite = iota
		otherSize
		sameSize
	)
	for _, c := range []struct {
		name    string
		head    bool // the role may HEAD the manifest, but not read it
		untimed bool // the store's listings give no times either
		resumed bool // by a resume with no snapshot saved, nor a --prev-manifest file
		write   rewrite
	}{
		{name: "HEAD denied, unchanged"},
		{name: "HEAD denied, rewritten at another size", write: otherSize},
		{name: "HEAD denied, rewritten at its size in a later second", write: sameSize},
		{name: "HEAD denied, on a store that lists no times, rewritten at another size", untimed: true, write: otherSize},
		{name: "HEAD allowed, unchanged", head: true},
		{name: "HEAD allowed, rewritten at its size", head: true, write: sameSize},
		{name: "a resume with no snapshot, HEAD denied, unchanged", resumed: true},
		{name: "a resume with no snapshot, HEAD denied, rewritten at another size", resumed: true, write: otherSize},
		{name: "a resume with no snapshot, HEAD denied, rewritten at its size in a later second", resumed: true,
			write: sameSize},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix, id, key, client := etaglessParent2081(t, e, true, c.untimed)
			if c.head {
				client = unreadManifests2111(client, prefix, id)
			} else {
				client = deniedManifests2081(client, prefix, id)
			}
			var warn bytes.Buffer
			var p *syncParent
			if c.resumed {
				t.Cleanup(func() { _ = resume.DeleteParentSnapshotNoting(resumed2111, io.Discard) })
				mixed := false
				state := &resume.UploadState{UploadID: resumed2111, Bucket: e.bucket, Prefix: prefix,
					Settings: &resume.UploadSettings{PreviousUploadID: id, AllowMixedRoots: &mixed}}
				var err error
				p, err = resumedParent(ctx, &warn, client, nil, state, nil)
				require.NoError(t, err, warn.String())
			} else {
				var err error
				p, err = incrementalParent(ctx, &warn, client, e.bucket, prefix, id, parentRole{})
				require.NoError(t, err, warn.String())
				require.NotNil(t, p, warn.String())
				local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
				require.NoError(t, err)
				store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
				require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local,
					storedVersion(store, id, false)), warn.String())
			}
			require.NotNil(t, p, warn.String())
			require.Contains(t, warn.String(), "can't be read", "the role may not read the manifest")
			listed, ok := p.objects[key]
			require.True(t, ok)
			require.Empty(t, listed, "the listing gave no ETag of the manifest")
			if c.write != none {
				rewrite2081(t, e, prefix, id, key, c.write == sameSize)
			}
			err := p.verify(ctx)
			if c.write == none {
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "the check at the write sees the manifest rewritten since the upload started")
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, "was rewritten")
		})
	}
}

// TestIncrementalParent_AReadDeniedRoleRefusesAManifestRewrittenSinceItsListing
// pins #2111 item 2's HEAD of the manifest a role may not read: one that
// finds it of another size than the listing gave, rewritten after the upload
// started, refuses the upload then, before anything is stored, as a change
// while it ran. Its ETag was taken for the manifest listed, so the check at
// the write would have matched it.
func TestIncrementalParent_AReadDeniedRoleRefusesAManifestRewrittenSinceItsListing(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	prefix, id, key, client := etaglessParent2081(t, e, true, false)
	client = unreadManifests2111(client, prefix, id)
	var warn bytes.Buffer
	p, err := incrementalParent(ctx, &warn, client, e.bucket, prefix, id, parentRole{})
	require.NoError(t, err, warn.String())
	require.NotNil(t, p, warn.String())
	local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	rewrite2081(t, e, prefix, id, key, false)
	store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
	err = checkIncrementalParentData(ctx, &warn, p, parentRole{}, local, storedVersion(store, id, false))
	require.Error(t, err, warn.String())
	var changed *incrementalParentChangedError
	require.True(t, errors.As(err, &changed), "%v", err)
	assert.ErrorContains(t, err, "was rewritten (a HEAD of s3://"+e.bucket+"/"+key)
	assert.ErrorContains(t, err, "not the")
	assert.ErrorContains(t, err, "while the upload ran")
	assert.NotContains(t, err.Error(), "just before this version's manifest was written", "the check ran at the start")
}

// untimedFrom2111 is base on a store whose listings give the time each
// object was last modified until untimed is set, and none from then on.
func untimedFrom2111(base *s3.Client, untimed *atomic.Bool) *s3.Client {
	strip := middleware.InitializeMiddlewareFunc("untimedFrom2111", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if l, ok := out.Result.(*s3.ListObjectsV2Output); ok && err == nil && untimed.Load() {
			for i := range l.Contents {
				l.Contents[i].LastModified = nil
			}
		}
		return out, md, err
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(strip, middleware.After)
		})
	})
}

// TestIncrementalParent_TheCheckAtTheWriteSaysWhatItCantTell pins #2111
// item 3. On a store whose listings give no ETags, a role that may neither
// read nor HEAD the manifest of the version an `upload --incremental`
// builds on leaves the check at the write its size and the time it was
// listed as last modified to tell a rewrite of it by. Where a listing gives
// no time, a manifest of its size written over it can't be told: a resume
// says so (#2081), but the check at the write said nothing, and the version
// was recorded. It says so now, once, and not again of a manifest the
// resume said it of.
func TestIncrementalParent_TheCheckAtTheWriteSaysWhatItCantTell(t *testing.T) {
	for _, c := range []struct {
		name           string
		untimed        bool // the store's listings give no times
		untimedAtWrite bool // only by the write
		resumed        bool // the upload is resumed from its snapshot
		sameSize       bool // a manifest of its size is written over it before the write
		atWrite        bool // the check at the write warns
		atResume       bool // the resume warns
	}{
		{name: "on a store that lists times, unchanged"},
		{name: "on a store that lists no times, unchanged", untimed: true, atWrite: true},
		{name: "on a store that lists no times, rewritten at its size", untimed: true, sameSize: true, atWrite: true},
		{name: "on a store that lists no times by the write", untimedAtWrite: true, atWrite: true},
		{name: "a resume on a store that lists times, unchanged", resumed: true},
		{name: "a resume on a store that lists no times", resumed: true, untimed: true, atResume: true},
		{name: "a resume on a store that lists no times by the write", resumed: true, untimedAtWrite: true,
			atWrite: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix, id, key, client := etaglessParent2081(t, e, true, c.untimed)
			var untimed atomic.Bool
			client = deniedManifests2081(untimedFrom2111(client, &untimed), prefix, id)
			var warn bytes.Buffer
			p, err := incrementalParent(ctx, &warn, client, e.bucket, prefix, id, parentRole{})
			require.NoError(t, err, warn.String())
			require.NotNil(t, p, warn.String())
			local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
			require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local,
				storedVersion(store, id, false)), warn.String())
			version := parentRole{}.version(id)
			if c.resumed {
				saveParentSnapshot(&warn, resumed2111, p, "")
				t.Cleanup(func() { _ = resume.DeleteParentSnapshotNoting(resumed2111, io.Discard) })
				mixed := false
				state := &resume.UploadState{UploadID: resumed2111, Bucket: e.bucket, Prefix: prefix,
					Settings: &resume.UploadSettings{PreviousUploadID: id, AllowMixedRoots: &mixed}}
				version = parentRole{resumed: resumed2111}.version(id)
				warn.Reset()
				p, err = resumedParent(ctx, &warn, client, nil, state, nil)
				require.NoError(t, err, warn.String())
				require.NotNil(t, p)
				assert.Equal(t, c.atResume, strings.Contains(warn.String(), untold2081), warn.String())
			}
			before := warn.Len()
			if c.sameSize {
				atItsSize2081(t, e, key)
			}
			untimed.Store(c.untimedAtWrite)
			require.NoError(t, p.verify(ctx), "a rewrite of its size can't be told")
			told := warn.String()[before:]
			assert.Equal(t, c.atWrite, strings.Contains(told, untold2081), told)
			if !c.atWrite {
				return
			}
			assert.Contains(t, told, "the snapshot of "+version+" holds no ETag of s3://"+e.bucket+"/"+key)
			assert.Contains(t, told, "a HEAD of it was denied", "it says why no HEAD gave an ETag")
			assert.Contains(t, told, "nor does the store's listing give a time it was last modified")
			assert.Contains(t, told, "of the size it had then")
			require.NoError(t, p.verify(ctx))
			assert.Equal(t, told, warn.String()[before:], "it is said once")
		})
	}
}

// TestRunOneSync_TheCheckAtTheWriteSaysWhatItCantTell pins #2111 item 3 for
// a `cargoship ghostship run` cycle: a write-only writer, on a store whose
// listings give no ETags and no times, may not HEAD the manifest of its
// cached parent, so the check at the write can't tell one of its size
// written over it. The heartbeat says so, of a cycle that stores files and
// of one that only records deletions.
func TestRunOneSync_TheCheckAtTheWriteSaysWhatItCantTell(t *testing.T) {
	for _, deletes := range []bool{false, true} {
		t.Run(fmt.Sprintf("only deletions: %v", deletes), func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, _, _ := writeOnlyPackedWriter(t, e)
			touchFile(t, p.sourcePath, "b.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			v2 := res.Result.UploadID
			p.s3Client = untimedListings2081(etaglessRoleOn2075(e.s3, false))
			if deletes {
				require.NoError(t, os.Remove(filepath.Join(p.sourcePath, "b.dat")))
				p.trackDeletes, p.maxDeletePercent = true, 100
			} else {
				touchFile(t, p.sourcePath, "c.dat", randomText(t, 5<<20+1<<19), time.Now().Add(-30*time.Minute))
			}
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
			require.Equal(t, deletes, len(res.Delta.GetChangedFiles()) == 0, "only deletions")
			w := heartbeatWarning(res)
			t.Logf("warning: %s", w)
			assert.Contains(t, w, "the snapshot of the version this cycle builds on (upload "+v2+") holds no ETag of s3://"+
				e.bucket+"/"+manifestKeyOf(p.prefix, v2))
			assert.Contains(t, w, untold2081)
			assert.Contains(t, w, "nor does the store's listing give a time it was last modified")
		})
	}
}
