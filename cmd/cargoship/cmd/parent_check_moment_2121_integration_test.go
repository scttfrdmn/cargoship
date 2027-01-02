//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// deniedFrom2121 is client with every request of the manifest objects of
// upload id under prefix refused AccessDenied once denied is set, as a role
// that may not read nor HEAD them (deniedManifests2081).
func deniedFrom2121(client *s3.Client, denied *atomic.Bool, prefix, id string) *s3.Client {
	manifests := manifest.ManifestObjectKeys(prefix, id)
	return withS3Middleware(client, func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		if denied.Load() && slices.Contains(manifests, requestKey(in)) {
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
}

// TestParentCheck_SaysWhenItCouldntRun pins #2121 review L1 and L2. The check
// of the version an `upload --incremental` builds on runs when the upload
// starts, again when a resume of it starts, and just before the new version's
// manifest is written. A check that can't run refuses the version, and says
// when it ran. A resume's start said "just before this version's manifest
// was written", as the write does, on each way there: a HEAD of the manifest
// a listing gave no ETag of that is denied, or gives none where one did
// (#2026, #2081), and the two #2111 adds, once a store that listed ETags
// stops: a HEAD that is denied, or gives none either. A role that may not
// HEAD the manifest is refused once the store stops listing ETags, at the
// write and at a resume (L2): the check can't show it unchanged.
func TestParentCheck_SaysWhenItCouldntRun(t *testing.T) {
	const (
		atUploadWrite = iota
		atResumeStart
		atResumeWrite
	)
	for _, route := range []struct {
		name     string
		etagless bool // the store's listings give no ETags from the first
		denied   bool // the role may not read nor HEAD the manifest, from when the route starts
		stops    bool // the store stops giving ETags, from when the route starts
		reads    bool // no HEAD or read gives one either then
		why      string
	}{
		{name: "a HEAD of a manifest no listing gives an ETag of, denied", etagless: true, denied: true,
			why: "its manifest, which its listing gave none for: "},
		{name: "a HEAD of a manifest no listing gives an ETag of, with none", etagless: true, stops: true, reads: true,
			why: "its manifest, which its listing gave no ETag for, gave none either"},
		{name: "a store that stops listing ETags, the HEAD denied", stops: true, denied: true,
			why: "its manifest, which its listing gave none for, though one was given of it when the snapshot of it " +
				"was taken: "},
		{name: "a store that stops reporting ETags", stops: true, reads: true, why: stoppedReporting2111},
	} {
		for _, moment := range []int{atUploadWrite, atResumeStart, atResumeWrite} {
			name := route.name + map[int]string{atUploadWrite: ", at the upload's write",
				atResumeStart: ", at the resume's start", atResumeWrite: ", at the resume's write"}[moment]
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				ctx := context.Background()
				prefix, id, key, client := etaglessParent2081(t, e, true, false)
				if !route.etagless {
					client = e.s3
				}
				var on atomic.Bool
				if route.stops {
					client = stoppedETags2111(client, &on, route.reads)
				}
				if route.denied {
					client = deniedFrom2121(client, &on, prefix, id)
				}
				var warn bytes.Buffer
				p, err := incrementalParent(ctx, &warn, client, e.bucket, prefix, id, parentRole{})
				require.NoError(t, err, warn.String())
				require.NotNil(t, p, warn.String())
				local, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
				require.NoError(t, err)
				store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
				require.NoError(t, checkIncrementalParentData(ctx, &warn, p, parentRole{}, local,
					storedVersion(store, id, false)), warn.String())
				role := parentRole{}
				if moment != atUploadWrite {
					saveParentSnapshot(&warn, resumed2111, p, "")
					t.Cleanup(func() { _ = resume.DeleteParentSnapshotNoting(resumed2111, io.Discard) })
					role = parentRole{resumed: resumed2111, again: fmt.Sprintf("run `cargoship resume %s` again", resumed2111)}
				}
				mixed := false
				state := &resume.UploadState{UploadID: resumed2111, Bucket: e.bucket, Prefix: prefix,
					Settings: &resume.UploadSettings{PreviousUploadID: id, AllowMixedRoots: &mixed}}
				if moment == atResumeWrite {
					p, _, err = resumeChecks(ctx, &warn, client, nil, state, role, nil)
					require.NoError(t, err, "the check passes when the resume starts: %s", warn.String())
					require.NotNil(t, p)
				}
				on.Store(true)
				if moment == atResumeStart {
					_, _, err = resumeChecks(ctx, &warn, client, nil, state, role, nil)
				} else {
					err = p.verify(ctx)
					var changed *parentChangedError
					require.True(t, errors.As(err, &changed), "%v", err)
					err = incrementalParentError(role, changed) // as incrementalGuard says it
				}
				require.Error(t, err, "it can't be shown unchanged")
				t.Log(err)
				reason := "couldn't be checked just before this version's manifest was written: "
				if moment == atResumeStart {
					reason = "couldn't be checked when this resume started, before it stored anything: "
					assert.NotContains(t, err.Error(), "just before this version's manifest was written")
					// #2121 delta review L1: a check that can't run shows no change,
					// so the upload isn't said to be one that can't be resumed, and
					// no command that deletes what it stored is given.
					assert.NotContains(t, err.Error(), "can't be resumed")
					assert.NotContains(t, err.Error(), "cargoship delete s3://")
				}
				assert.ErrorContains(t, err, reason)
				assert.ErrorContains(t, err, route.why)
				assert.ErrorContains(t, err, key, "it names the manifest")
				if route.denied {
					assert.ErrorContains(t, err, "AccessDenied")
				}
				assert.NotContains(t, err.Error(), "was rewritten", "nothing shows a rewrite")
				if moment != atUploadWrite {
					assert.ErrorContains(t, err, fmt.Sprintf("upload %s's local resume state is kept: run `cargoship "+
						"resume %s` again", resumed2111, resumed2111))
				}
			})
		}
	}
}
