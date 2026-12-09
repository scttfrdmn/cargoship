//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// resumed2081 is the ID of the interrupted upload whose parent snapshot the
// #2081 pins save and resume.
const resumed2081 = "20261209-2081208120812081"

// untold2081 is the clause of a resume's warning that a rewrite of its
// parent's manifest can't be told (#2081).
const untold2081 = "can't be told from it"

// etaglessParent2081 stores a version under a new prefix, and returns the
// prefix, its upload ID, the key of its manifest, and a client of a store
// whose listings give no ETags (etaglessListings2070). With head unset, the
// client's role may neither read nor HEAD the version's manifest objects, as
// a role that can't use them.
func etaglessParent2081(t *testing.T, e *uploadEmulator, head bool) (prefix, id, key string, client *s3.Client) {
	t.Helper()
	prefix = fmt.Sprintf("resume-etagless-2081-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2081 a\n", "b.txt": "cargoship-test 2081 b\n"})
	id = e.uploadedIDWith(t, src, prefix)
	key = manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	client = etaglessListings2070(e.s3)
	if head {
		return prefix, id, key, client
	}
	return prefix, id, key, deniedManifests2081(client, prefix, id)
}

// deniedManifests2081 is client as a role that may neither read nor HEAD
// the manifest objects of version id under prefix sees S3.
func deniedManifests2081(client *s3.Client, prefix, id string) *s3.Client {
	manifests := manifest.ManifestObjectKeys(prefix, id)
	return withS3Middleware(client, func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if slices.Contains(manifests, requestKey(in)) {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
}

// startOn2081 takes and saves the snapshot of version id under prefix that
// an `upload --incremental` on it takes when it starts, through client,
// with the version's manifest as --prev-manifest, and returns the state a
// resume of the upload reads.
func startOn2081(t *testing.T, e *uploadEmulator, client *s3.Client, prefix, id string) *resume.UploadState {
	t.Helper()
	ctx := context.Background()
	var warn bytes.Buffer
	p, err := incrementalParent(ctx, &warn, client, e.bucket, prefix, id, parentRole{})
	require.NoError(t, err, warn.String())
	require.NotNil(t, p, warn.String())
	local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
	require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local, storedVersion(store, id, false)),
		warn.String())
	saveParentSnapshot(&warn, resumed2081, p, "")
	t.Cleanup(func() { _ = resume.DeleteParentSnapshot(resumed2081) })
	mixed := false
	return &resume.UploadState{UploadID: resumed2081, Bucket: e.bucket, Prefix: prefix,
		Settings: &resume.UploadSettings{PreviousUploadID: id, AllowMixedRoots: &mixed}}
}

// rewrite2081 writes a manifest over the one at key: another one, with its
// last file left out, or, with sameSize, the same one with other bytes of
// its size, the gzip header's MTIME changed.
func rewrite2081(t *testing.T, e *uploadEmulator, prefix, id, key string, sameSize bool) {
	t.Helper()
	ctx := context.Background()
	if !sameSize {
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Greater(t, len(m.Files), 1)
		m.Files = m.Files[:len(m.Files)-1]
		require.NoError(t, m.UploadToS3(ctx, e.s3, true))
		return
	}
	got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = body.ReadFrom(got.Body)
	require.NoError(t, got.Body.Close())
	require.NoError(t, err)
	put := body.Bytes()
	require.Greater(t, len(put), 8)
	put[4]++
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(put), ContentEncoding: got.ContentEncoding, ContentType: got.ContentType})
	require.NoError(t, err)
}

// TestResumedParent_OnAStoreWhoseListingsGiveNoETags pins #2081's check of
// the version an interrupted `upload --incremental` builds on, on a store
// whose listings give no ETags, before the resume and at the write:
//   - A role that may HEAD the version's manifest saves the ETag its HEAD
//     gave in the snapshot, and the resume and the write HEAD it again: any
//     rewrite is refused.
//   - One that may not saves its size: a rewrite of another size is
//     refused, and one of its size can't be told, which the resume says.
//   - A snapshot an earlier build saved records neither, which it says too.
func TestResumedParent_OnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	type rewrite int
	const (
		none rewrite = iota
		otherSize
		sameSize
	)
	for _, c := range []struct {
		name          string
		head          bool
		deniedLater   bool    // the resume's role may not HEAD the manifest
		before, write rewrite // before the resume, and after its check, before the write
		refused       string  // "" when the resume isn't refused
		atWrite       bool    // refused at the write
		warned        bool    // with untold2081
		sized         bool    // and "at the size it had then"
	}{
		{name: "HEAD allowed, unchanged", head: true},
		// A HEAD that fails can't show the manifest the snapshot holds
		// the ETag of unchanged.
		{name: "HEAD allowed, then denied to the resume", head: true, deniedLater: true,
			refused: "couldn't be checked"},
		{name: "HEAD allowed, rewritten before the resume", head: true, before: otherSize, refused: "was rewritten"},
		{name: "HEAD allowed, rewritten at its size before the resume", head: true, before: sameSize,
			refused: "was rewritten"},
		{name: "HEAD allowed, rewritten at its size before the write", head: true, write: sameSize,
			refused: "was rewritten", atWrite: true},
		{name: "HEAD denied, unchanged", warned: true, sized: true},
		{name: "HEAD denied, rewritten before the resume", before: otherSize, refused: "was rewritten"},
		{name: "HEAD denied, rewritten at its size before the resume", before: sameSize, warned: true, sized: true},
		{name: "HEAD denied, rewritten before the write", write: otherSize, refused: "was rewritten", atWrite: true,
			warned: true, sized: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix, id, key, client := etaglessParent2081(t, e, c.head)
			state := startOn2081(t, e, client, prefix, id)
			snap, err := resume.LoadParentSnapshot(resumed2081)
			require.NoError(t, err)
			require.NotNil(t, snap)
			require.Empty(t, snap.Objects[key], "the listing gave no ETag of the manifest")
			u, ok := snap.Unlisted[key]
			require.True(t, ok, "the snapshot records the manifest it holds with no ETag")
			require.NotNil(t, u.Size, "with the size listed")
			if c.head {
				assert.NotEmpty(t, u.ETag, "and the ETag the upload's HEAD of it gave")
			} else {
				assert.Empty(t, u.ETag, "no read or HEAD gave one")
			}
			if c.before != none {
				rewrite2081(t, e, prefix, id, key, c.before == sameSize)
			}
			if c.deniedLater {
				client = deniedManifests2081(client, prefix, id)
			}

			var warn bytes.Buffer
			p, err := resumedParent(ctx, &warn, client, nil, state, nil)
			if c.refused != "" && !c.atWrite {
				require.Error(t, err, warn.String())
				var changed *parentChangedError
				assert.True(t, errors.As(err, &changed), "%v", err)
				assert.ErrorContains(t, err, c.refused)
				return
			}
			require.NoError(t, err, warn.String())
			require.NotNil(t, p)
			assert.Equal(t, c.warned, strings.Contains(warn.String(), untold2081), warn.String())
			assert.Equal(t, c.sized, strings.Contains(warn.String(), "at the size it had then"), warn.String())
			if c.write != none {
				rewrite2081(t, e, prefix, id, key, c.write == sameSize)
			}
			err = p.verify(ctx)
			if c.atWrite {
				require.Error(t, err, "the check at the write sees the manifest rewritten since the resume")
				assert.ErrorContains(t, err, c.refused)
				return
			}
			require.NoError(t, err)
		})
	}
	t.Run("a snapshot an earlier build saved", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id, key, client := etaglessParent2081(t, e, true)
		state := startOn2081(t, e, client, prefix, id)
		snap, err := resume.LoadParentSnapshot(resumed2081)
		require.NoError(t, err)
		snap.Unlisted = nil // as a build before #2081 saved it
		require.NoError(t, resume.SaveParentSnapshot(resumed2081, snap))
		var warn bytes.Buffer
		p, err := resumedParent(context.Background(), &warn, client, nil, state, nil)
		require.NoError(t, err)
		require.NotNil(t, p)
		assert.Contains(t, warn.String(), key)
		assert.Contains(t, warn.String(), snapshotRecordsNone)
		assert.Contains(t, warn.String(), untold2081)
		assert.NotContains(t, warn.String(), "at the size it had then", "no size was recorded")
	})
}
