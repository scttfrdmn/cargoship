package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRootedRootsOf pins the #2553 review's N3: a version held rooted may be
// under /p/uploads/<id>/ (#2132) or /p//uploads/<id>/ (#2545), in the order
// the readers look, and there are none at a bucket root.
func TestRootedRootsOf(t *testing.T) {
	for _, prefix := range []string{"p", "/p", "p/", "/p/"} {
		assert.Equal(t, []string{"/p/uploads/v1/", "/p//uploads/v1/"}, rootedRootsOf(prefix, "v1"), prefix)
	}
	assert.Equal(t, []string{"/w/x/uploads/v1/", "/w/x//uploads/v1/"}, rootedRootsOf("w/x", "v1"))
	assert.Nil(t, rootedRootsOf("", "v1"))
}

// TestRootedAncestorMessages_NameTheRootAndItsUpload pins the #2553
// review's N3 for what no cycle in the integration tests meets: versions
// held rooted under both roots, and a denied listing of several. Each root
// named goes with the upload a release stored there: s3://b//p (#2132) for
// /p/uploads/<id>/, and s3://b//p/ (#2545) for /p//uploads/<id>/.
func TestRootedAncestorMessages_NameTheRootAndItsUpload(t *testing.T) {
	p := syncRunParams{bucket: "b", prefix: "p"}
	for _, tc := range []struct {
		name  string
		at    rootedRoots
		ids   []string
		where string
		to    string // with join "and"
	}{
		{"under /p/uploads/<id>/", rootedRoots{"v1": {"/p/uploads/v1/"}}, []string{"v1"},
			"s3://b//p/uploads/v1/", "an upload to s3://b//p (#2132)"},
		{"under /p//uploads/<id>/", rootedRoots{"v1": {"/p//uploads/v1/"}}, []string{"v1"},
			"s3://b//p//uploads/v1/", "an upload to s3://b//p/ (#2545)"},
		{"one under each", rootedRoots{"v1": {"/p/uploads/v1/"}, "v2": {"/p//uploads/v2/"}}, []string{"v1", "v2"},
			"s3://b//p/uploads/v1/, s3://b//p//uploads/v2/", "uploads to s3://b//p (#2132) and s3://b//p/ (#2545)"},
		{"one under both", rootedRoots{"v1": {"/p/uploads/v1/", "/p//uploads/v1/"}}, []string{"v1"},
			"s3://b//p/uploads/v1/ and s3://b//p//uploads/v1/", "uploads to s3://b//p (#2132) and s3://b//p/ (#2545)"},
		{"two under one", rootedRoots{"v1": {"/p//uploads/v1/"}, "v2": {"/p//uploads/v2/"}}, []string{"v1", "v2"},
			"s3://b//p//uploads/v1/, s3://b//p//uploads/v2/", "an upload to s3://b//p/ (#2545)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.where, rootedWhere(p, tc.at, tc.ids))
			assert.Equal(t, tc.to, rootedUploadsTo(p, tc.at, tc.ids, "and"))
			held := heldRootedAncestors(p, tc.at, tc.ids, false)
			assert.Contains(t, held, " under "+tc.where+", where a release before v0.44.0, or a resume before "+
				"v0.44.0, stored them for "+tc.to)
		})
	}

	// A denied listing tells nothing of where they are: each may be under
	// either root.
	msg := rootedUnlisted(p, []string{"v1", "v2"}, errors.New("AccessDenied"))
	assert.Equal(t, "held rooted under s3://b//p/uploads/v1/ or s3://b//p//uploads/v1/, s3://b//p/uploads/v2/ or "+
		"s3://b//p//uploads/v2/, where a release before v0.44.0, or a resume before v0.44.0, stored the objects of an "+
		"upload to s3://b//p (#2132) or s3://b//p/ (#2545), which this writer's role can't list (AccessDenied)", msg)

	// Strays name the roots their objects are under.
	assert.Contains(t, rootedStrays(p, rootedRoots{"v1": {"/p//uploads/v1/"}}, []string{"v1"}),
		"Objects of upload v1 are still under s3://b//p//uploads/v1/, with no manifest that names them")
}
