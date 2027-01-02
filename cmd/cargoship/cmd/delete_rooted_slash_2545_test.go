package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestProbeRootedOrphan_EachOwnRoot pins the probe of #2545: an upload has
// two rooted roots of its own, /p/uploads/<id>/ and /p//uploads/<id>/, where
// a sync before v0.44.0 to s3://b//p/ stored one. Each is listed, past one
// whose listing failed, so an object under the second refuses though the
// first's listing was refused, and a listing of each that failed is named.
func TestProbeRootedOrphan_EachOwnRoot(t *testing.T) {
	ctx := context.Background()
	const r1, r2 = "/p/uploads/u/", "/p//uploads/u/"
	for name, deny := range map[string]func(string) bool{
		"listed":                  nil,
		"past a refusal of " + r1: func(p string) bool { return p == r1 },
	} {
		f := newFakeLister2298(r2 + manifest.PartialManifestFileNameGZ)
		f.deny = deny
		_, err := probeRootedOrphan(ctx, f, "b", "p", "u", nil, nil)
		require.Error(t, err, "an object under %s, %s", r2, name)
		assert.Contains(t, err.Error(), "refusing to delete upload u: it has no manifest, and objects of it are under "+
			"s3://b/"+r2+", where a release before v0.52.0 stored an upload to s3://b//p/.", name)
		err = notStoredError(ctx, f, "b", "p", "u", nil, errors.New("NoSuchKey"))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "objects of it are under s3://b/"+r2, name)
	}

	f := newFakeLister2298()
	f.deny = func(p string) bool { return strings.HasPrefix(p, "/") }
	err := notStoredError(ctx, f, "b", "p", "u", nil, errors.New("NoSuchKey"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "whether anything is stored under s3://b/"+r1+", where a release before v0.52.0 "+
		"stored an upload to s3://b//p, and s3://b/"+r2+", where a release before v0.52.0 stored an upload to "+
		"s3://b//p/, can't be told (")
	probe, err := probeRootedOrphan(ctx, f, "b", "p", "u", nil, nil)
	require.NoError(t, err)
	var w bytes.Buffer
	// #2988 review, round 4: a version records the prefix "/p", so a release
	// before v0.44.0 may have stored objects of the upload there. (No ID is
	// judged by its shape any more, #3166.)
	err = probe.judge(&w, "b", "p", "u", []*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion, Prefix: "/p"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `as upload a records the prefix "/p"`)
	// With no such version, nothing of it is there, which is noted.
	require.NoError(t, probe.judge(&w, "b", "p", "20261229-0123456789abcdef",
		[]*manifest.Manifest{{UploadID: "a", Version: manifest.ManifestVersion}}))
	assert.Contains(t, w.String(), "Rooted roots:     s3://b/"+r1+", where a release before v0.52.0 stored an upload to "+
		"s3://b//p, isn't listed: S3 refused it (")
	assert.Contains(t, w.String(), "Rooted roots:     s3://b/"+r2+", where a release before v0.52.0 stored an upload to "+
		"s3://b//p/, isn't listed: S3 refused it (")
	assert.NotContains(t, w.String(), "⚠️")
	w.Reset()
	probe.notLookedAt(&w, "b")
	assert.Contains(t, w.String(), "Rooted roots:     s3://b/"+r1+" isn't listed, as S3 refused it")
	assert.Contains(t, w.String(), "Rooted roots:     s3://b/"+r2+" isn't listed, as S3 refused it")
}
