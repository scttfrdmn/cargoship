package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestProbeRootedOrphan_EachFailedListingIsJudged pins the probe's record of
// #2545: a listing of each of an upload's two rooted roots of its own that
// failed, of the objects there and of the multipart uploads open there, is
// judged and named, not only the first.
func TestProbeRootedOrphan_EachFailedListingIsJudged(t *testing.T) {
	ctx := context.Background()
	const r1, r2 = "/p/uploads/u/", "/p//uploads/u/"
	f := newFakeLister2298()
	f.deny = func(p string) bool { return strings.HasPrefix(p, "/") }
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	open := []*rootedListing{{root: r1, err: denied}, {root: r2, err: denied}}
	probe, err := probeRootedOrphan(ctx, f, "b", "p", "u", open, nil)
	require.NoError(t, err)
	require.NotNil(t, probe)
	require.Len(t, probe.objects, 2, "both roots' listings failed")
	var w bytes.Buffer
	// #2988 review, round 4: for an upload no version of which records the
	// rooted prefix, it notes each.
	require.NoError(t, probe.judge(&w, "b", "p", "20261229-0123456789abcdef",
		[]*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}}))
	assert.Contains(t, w.String(), "the multipart uploads open under s3://b/"+r1+", where a release before v0.52.0 "+
		"stored an upload to s3://b//p, aren't listed: S3 refused it")
	assert.Contains(t, w.String(), "the multipart uploads open under s3://b/"+r2+", where a release before v0.52.0 "+
		"stored an upload to s3://b//p/, aren't listed: S3 refused it")
	w.Reset()
	probe.notLookedAt(&w, "b")
	assert.Equal(t, 4, strings.Count(w.String(), "Rooted roots:"), "beside the result, each:\n%s", w.String())

	// One that does is refused (no ID is judged by its shape, nor a format,
	// any more, #3166).
	err = probe.judge(&w, "b", "p", "u", []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion, Prefix: "/p"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "whether objects of it are under s3://b/"+r1+" too")
	err = (&rootedOrphanProbe{open: []*rootedListing{{root: r1, err: denied}, {root: r2, err: errors.New("SlowDown")}}}).
		judge(&w, "b", "p", "20261229-0123456789abcdef", nil)
	require.ErrorContains(t, err, "Fix the listing", "a failure but S3's refusal at either refuses")
	assert.Contains(t, err.Error(), "s3://b/"+r2)

	err = notStoredError(ctx, newFakeLister2298(), "b", "p", "u", open[1:], errors.New("NoSuchKey"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "whether a multipart upload of it is open under s3://b/"+r2+", where a release "+
		"before v0.52.0 stored an upload to s3://b//p/, can't be told (")
}

// TestRecheckedRootedOpen_RootByRoot pins the re-check of #2545: the
// multipart uploads under each of an upload's two rooted roots of its own
// are listed on their own, and the re-check just before the delete compares
// root by root. A listing of /p/uploads/<id>/ that listed at the first look
// and fails now is refused though that of /p//uploads/<id>/ was refused
// both times.
func TestRecheckedRootedOpen_RootByRoot(t *testing.T) {
	const r1, r2 = "/p/uploads/u/", "/p//uploads/u/"
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	other := errors.New("InvalidRequest")
	l := func(root string, err error) *rootedListing { return &rootedListing{root: root, err: err} }
	for _, tc := range []struct {
		name        string
		before, now []*rootedListing
		want        string // "" for none
	}{
		{"both listed", nil, nil, ""},
		{"the same refused both times", []*rootedListing{l(r2, denied)}, []*rootedListing{l(r2, denied)}, ""},
		{"listed, then refused, past a refusal of the other both times", []*rootedListing{l(r2, denied)},
			[]*rootedListing{l(r1, denied), l(r2, denied)}, "under s3://b/" + r1 + " failed"},
		{"refused, then listed", []*rootedListing{l(r1, denied), l(r2, denied)}, []*rootedListing{l(r1, denied)},
			"under s3://b/" + r2 + ", which failed before the prompt"},
		{"refused, then failed otherwise", []*rootedListing{l(r1, denied), l(r2, denied)},
			[]*rootedListing{l(r1, denied), l(r2, other)}, "under s3://b/" + r2 + " failed otherwise"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := recheckedRootedOpen("u", "b", tc.before, tc.now)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unable to re-check upload u just before the delete, so nothing was deleted")
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
