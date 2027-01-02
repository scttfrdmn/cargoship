//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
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

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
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
// whose listings give no ETags (etaglessListings2070), and with untimed no
// times either (untimedListings2081). With head unset, the client's role may
// neither read nor HEAD the version's manifest objects, as a role that can't
// use them.
func etaglessParent2081(t *testing.T, e *uploadEmulator, head, untimed bool) (prefix, id, key string, client *s3.Client) {
	t.Helper()
	prefix = fmt.Sprintf("resume-etagless-2081-%d", time.Now().UnixNano())
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2081 a\n", "b.txt": "cargoship-test 2081 b\n"})
	id = e.uploadedIDWith(t, src, prefix)
	key = manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	client = etaglessListings2070(e.s3)
	if untimed {
		client = untimedListings2081(client)
	}
	if head {
		return prefix, id, key, client
	}
	return prefix, id, key, deniedManifests2081(client, prefix, id)
}

// untimedListings2081 is base on a store whose listings give no time an
// object was last modified, as well as no ETag: each object a ListObjectsV2
// returns has its LastModified dropped (#2101 review).
func untimedListings2081(base *s3.Client) *s3.Client {
	strip := middleware.InitializeMiddlewareFunc("untimedListings2081", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if l, ok := out.Result.(*s3.ListObjectsV2Output); ok && err == nil {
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

// epochListings2081 is base on a store whose listings give every object the
// same time, the Unix epoch, as a gateway that doesn't know an object's time
// lists it (#2101 re-review).
func epochListings2081(base *s3.Client) *s3.Client {
	epoch := middleware.InitializeMiddlewareFunc("epochListings2081", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		out, md, err := next.HandleInitialize(ctx, in)
		if l, ok := out.Result.(*s3.ListObjectsV2Output); ok && err == nil {
			for i := range l.Contents {
				l.Contents[i].LastModified = aws.Time(time.Unix(0, 0).UTC())
			}
		}
		return out, md, err
	})
	return s3.New(base.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(epoch, middleware.After)
		})
	})
}

// inALaterSecond2081 waits until S3's clock is in a later second than the
// one the object at key was last modified in, so an object written over it
// is listed as last modified after it, on a store that keeps times to the
// second. It waits by S3's clock, not this machine's (#2604).
func inALaterSecond2081(t *testing.T, e *uploadEmulator, key string) {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)})
	require.NoError(t, err)
	newS3Clock(t).past(t, aws.ToTime(head.LastModified))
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
	t.Cleanup(func() { _ = resume.DeleteParentSnapshotNoting(resumed2081, io.Discard) })
	mixed := false
	return &resume.UploadState{UploadID: resumed2081, Bucket: e.bucket, Prefix: prefix,
		Settings: &resume.UploadSettings{PreviousUploadID: id, AllowMixedRoots: &mixed}}
}

// rewrite2081 writes a manifest over the one at key, in a later second than
// it was written in: another one, with its last file left out, or, with
// sameSize, the same one with other bytes of its size (atItsSize2081).
func rewrite2081(t *testing.T, e *uploadEmulator, prefix, id, key string, sameSize bool) {
	t.Helper()
	if sameSize {
		atItsSize2081(t, e, key)
		return
	}
	ctx := context.Background()
	inALaterSecond2081(t, e, key)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Greater(t, len(m.Files), 1)
	m.Files = m.Files[:len(m.Files)-1]
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// atItsSize2081 writes over the manifest at key, in a later second than it
// was written in, as a rewrite after the upload started is on a store that
// lists times to the second, the same manifest with other bytes of its
// size: the gzip header's MTIME (bytes 4 to 7) changed. It is stored as the
// manifest is, with its encoding and type, and still reads as a manifest.
func atItsSize2081(t *testing.T, e *uploadEmulator, key string) {
	t.Helper()
	ctx := context.Background()
	inALaterSecond2081(t, e, key)
	got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = body.ReadFrom(got.Body)
	require.NoError(t, got.Body.Close())
	require.NoError(t, err)
	put := bytes.Clone(body.Bytes())
	require.Greater(t, len(put), 8)
	put[4]++
	_, err = manifest.FromJSONCompressed(put)
	require.NoError(t, err, "still a manifest")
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
//   - One that may not saves its size and the time it was listed as last
//     modified: a rewrite of another size, or listed at another time, is
//     refused (#2101 review). On a store whose listings give no times
//     either, one of its size can't be told, which the resume says.
//   - A store that lists ETags by the resume lists the ETag held of the
//     manifest unchanged, and the "" held of the version's other objects
//     can't be compared with theirs: neither is a rewrite (#2101 review).
//   - A snapshot an earlier build saved records none of those, which it
//     says too.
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
		untimed       bool    // the store's listings give no times either
		epoch         bool    // the store's listings give every object the Unix epoch
		listsETags    bool    // the store lists ETags by the resume
		untimedLater  bool    // the store's listings give no times by the resume
		deniedLater   bool    // the resume's role may not HEAD the manifest
		before, write rewrite // before the resume, and after its check, before the write
		refused       string  // "" when the resume isn't refused
		atWrite       bool    // refused at the write
		warned        bool    // with untold2081
		sized         bool    // and "of the size it had then"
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
		{name: "HEAD allowed, the store lists ETags by the resume", head: true, listsETags: true},
		{name: "HEAD allowed, the store lists ETags by the resume, rewritten at its size before it", head: true,
			listsETags: true, before: sameSize, refused: "was rewritten"},
		{name: "HEAD denied, unchanged"},
		{name: "HEAD denied, rewritten before the resume", before: otherSize, refused: "was rewritten"},
		{name: "HEAD denied, rewritten at its size before the resume", before: sameSize, refused: "was rewritten"},
		{name: "HEAD denied, rewritten before the write", write: otherSize, refused: "was rewritten", atWrite: true},
		{name: "HEAD denied, rewritten at its size before the write", write: sameSize, refused: "was rewritten",
			atWrite: true},
		// A listing that gives no time is no time to compare: the resume
		// warns, as on a store that never gave one.
		{name: "HEAD denied, the store's listings give no times by the resume", untimedLater: true, warned: true,
			sized: true},
		// A time every object is listed at is no time either (#2101
		// re-review): a rewrite is listed at it too.
		{name: "HEAD denied, on a store that lists every object at the epoch, unchanged", epoch: true, warned: true,
			sized: true},
		{name: "HEAD denied, on a store that lists every object at the epoch, rewritten at its size before the resume",
			epoch: true, before: sameSize, warned: true, sized: true},
		{name: "HEAD denied, on a store that lists every object at the epoch, rewritten before the resume",
			epoch: true, before: otherSize, refused: "was rewritten"},
		{name: "HEAD denied, on a store that lists no times, unchanged", untimed: true, warned: true, sized: true},
		{name: "HEAD denied, on a store that lists no times, rewritten before the resume", untimed: true,
			before: otherSize, refused: "was rewritten"},
		{name: "HEAD denied, on a store that lists no times, rewritten at its size before the resume", untimed: true,
			before: sameSize, warned: true, sized: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix, id, key, client := etaglessParent2081(t, e, c.head, c.untimed)
			if c.epoch {
				client = epochListings2081(client)
			}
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
			if c.listsETags {
				client = e.s3
			}
			if c.untimedLater {
				client = untimedListings2081(client)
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
			assert.Equal(t, c.sized, strings.Contains(warn.String(), "of the size it had then"), warn.String())
			if c.warned {
				assert.Contains(t, warn.String(), "nor does the store's listing give a time it was last modified",
					"it says why a time doesn't tell either")
			}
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
	// An older manifest listed again: in a versioned bucket, the manifest the
	// upload judged is written over one of its size (atItsSize2081), and its
	// current version is deleted after the upload started, so the one before
	// it is current again, listed as last modified at its own, earlier time.
	for _, c := range []struct {
		name    string
		atWrite bool
	}{
		{name: "HEAD denied, an older manifest of its size listed again before the resume"},
		{name: "HEAD denied, an older manifest of its size listed again before the write", atWrite: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			_, err := e.s3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(e.bucket),
				VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
			require.NoError(t, err)
			prefix, id, key, client := etaglessParent2081(t, e, false, false)
			older, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err)
			atItsSize2081(t, e, key)
			state := startOn2081(t, e, client, prefix, id)
			olderBack := func() {
				t.Helper()
				cur, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
				require.NotEmpty(t, aws.ToString(cur.VersionId), "the bucket keeps versions")
				_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
					VersionId: cur.VersionId})
				require.NoError(t, err)
				back, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
				require.Equal(t, aws.ToString(older.ETag), aws.ToString(back.ETag), "the older manifest is back")
				require.Equal(t, aws.ToInt64(cur.ContentLength), aws.ToInt64(back.ContentLength), "at the same size")
				require.True(t, aws.ToTime(back.LastModified).Before(aws.ToTime(cur.LastModified)),
					"listed as last modified before the one the upload judged")
			}
			if !c.atWrite {
				olderBack()
			}
			var warn bytes.Buffer
			p, err := resumedParent(ctx, &warn, client, nil, state, nil)
			if !c.atWrite {
				require.Error(t, err, warn.String())
				var changed *parentChangedError
				assert.True(t, errors.As(err, &changed), "%v", err)
				assert.ErrorContains(t, err, "was rewritten")
				return
			}
			require.NoError(t, err, warn.String())
			assert.NotContains(t, warn.String(), untold2081)
			olderBack()
			err = p.verify(ctx)
			require.Error(t, err, "the check at the write sees the manifest replaced since the resume")
			assert.ErrorContains(t, err, "was rewritten")
		})
	}
	t.Run("a snapshot that records nothing of a final manifest it holds with no ETag", func(t *testing.T) {
		// #3170: every snapshot records each of them (parentSnapshot). A
		// resume took one that doesn't, as an earlier v0.52.0 build saved
		// it, as holding nothing of it. The review, finding 2: it was then
		// refused, and the way on, `resume clean <id>`, removed the upload's
		// progress. It is taken anew, with the warning a snapshot that can't
		// be read gets, which names its file and the manifest, and gives no
		// advice that removes anything.
		e := newUploadEmulator(t)
		prefix, id, key, client := etaglessParent2081(t, e, true, false)
		state := startOn2081(t, e, client, prefix, id)
		snap, err := resume.LoadParentSnapshot(resumed2081)
		require.NoError(t, err)
		require.NotEmpty(t, snap.Unlisted, "this build's snapshot records it")
		snap.Unlisted = nil
		require.NoError(t, resume.SaveParentSnapshot(resumed2081, snap))
		dir, err := resume.GetStateDir()
		require.NoError(t, err)
		path := filepath.Join(dir, resumed2081+resume.ParentSnapshotExtension)

		var warn bytes.Buffer
		p, err := resumedParent(context.Background(), &warn, client, nil, state, nil)
		require.NoError(t, err, warn.String())
		assert.NotNil(t, p)
		assert.Contains(t, warn.String(), "upload "+resumed2081+"'s snapshot of the version it builds on (upload "+id+
			"), as it was when the upload started, can't be used (the parent snapshot of upload "+resumed2081+
			" can't be used: its file, "+path+", holds the final manifest "+key+" with no ETag, and records nothing "+
			"else of it (unlisted)), so a rewrite of it before this resume isn't seen")
		assert.NotContains(t, warn.String(), "resume clean", "no advice removes the upload's progress")
		again, err := resume.LoadParentSnapshot(resumed2081)
		require.NoError(t, err, "the snapshot is taken anew")
		assert.True(t, again.TakenByResume)
		assert.NotEmpty(t, again.Unlisted, "and records the manifest")
	})
}

// TestResume_AWriteOnlyCyclesParentOnAStoreWhoseListingsGiveNoETags pins
// #2081 (#2101 review) through `cargoship resume` for a cycle's snapshot. A
// write-only writer's cycle, on a store whose listings give no ETags, may
// neither read nor HEAD the manifest of the version it builds on, so its
// snapshot holds no ETag of it, only the size and the time it was listed
// with. A resume of the interrupted cycle refused a manifest of another size
// only: one of its size written over it was recorded on, with a warning that
// it can't be told. The time listed tells it now, and an unchanged parent
// gets no warning.
func TestResume_AWriteOnlyCyclesParentOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	for _, rewritten := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewritten at its size: %v", rewritten), func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := interruptedSource(t)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)
			rewriteVersion(t, src, "v2")
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, deltaSourceCache, res.DeltaSource)
			parent := res.Result.UploadID
			rewriteVersion(t, src, "v3")
			id := e.interruptedCycle(t, p.prefix, func(ctx context.Context, endpoint string) error {
				held := p
				held.s3Client = etaglessRoleOn2075(s3.New(e.s3.Options(), func(o *s3.Options) {
					o.BaseEndpoint = aws.String(endpoint)
				}), false)
				_, err := runOneSync(ctx, held)
				return err
			})
			key := manifest.UploadKey(p.prefix, parent, manifest.ManifestFileNameGZ)
			snap, err := resume.LoadParentSnapshot(id)
			require.NoError(t, err)
			require.NotNil(t, snap, "the interrupted cycle saved the version it builds on")
			require.Equal(t, parent, snap.UploadID)
			require.Contains(t, snap.Objects, key)
			require.Empty(t, snap.Objects[key], "the listing gave no ETag of the parent's manifest")
			require.Contains(t, snap.Unlisted, key)
			require.Empty(t, snap.Unlisted[key].ETag, "no read or HEAD of it gave one")
			if rewritten {
				atItsSize2081(t, e, key)
			}

			strip, stripped := newETagStripper2014(t, substrateURL, "/"+e.bucket+"/"+key, "")
			t.Setenv("AWS_ENDPOINT_URL", strip)
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)
			out, err := runResumeCmd(t, id)
			require.Positive(t, stripped.Load(), "the resume's listings gave no ETags")
			if !rewritten {
				require.NoError(t, err, out)
				assert.NotContains(t, out, untold2081, "the time listed tells the manifest unchanged")
				assert.Contains(t, versionsUnder(t, e, p.prefix), id, "the resume records the version")
				return
			}
			require.Error(t, err, "a resume must not record a version on a parent rewritten since the cycle started: %s",
				out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			assert.ErrorContains(t, err, parent)
			assert.ErrorContains(t, err, "was rewritten")
			assert.NotContains(t, versionsUnder(t, e, p.prefix), id, "no version is recorded")
		})
	}
}
