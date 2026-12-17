package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRootedSlashUploadsPrefixes pins the helpers #2545 adds for the
// uploads/ trees a release before v0.44.0 stored under: /p/uploads/ for the
// prefix "/p", and /p//uploads/ for "/p/", which its sync recorded for
// s3://b//p/. The readers look under both, in that order, and each tree is
// that of the prefix recorded there.
func TestRootedSlashUploadsPrefixes(t *testing.T) {
	assert.Equal(t, "/x//uploads/", rootedSlashUploadsPrefix("x"))
	assert.Equal(t, "/x//uploads/", rootedSlashUploadsPrefix("/x/"))
	assert.Equal(t, "", rootedSlashUploadsPrefix("/"))
	for recorded, want := range map[string]string{"/x": "/x/uploads/", "/x/": "/x//uploads/", "/x//y/": "/x//y//uploads/",
		"x": "", "x/": "", "": ""} {
		assert.Equal(t, want, rootedUploadsPrefixOf(recorded), "%q", recorded)
	}

	assert.Equal(t, []string{"/p/uploads/", "/p//uploads/"}, RootedUploadsPrefixes("p"))
	assert.Equal(t, []string{"/p/uploads/", "/p//uploads/"}, RootedUploadsPrefixes("/p/"))
	assert.Nil(t, RootedUploadsPrefixes(""))
	assert.Equal(t, "/p", RootedPrefixStoredUnder("/p/uploads/"))
	assert.Equal(t, "/p/", RootedPrefixStoredUnder("/p//uploads/"))
	for _, base := range RootedUploadsPrefixes("x//y") {
		assert.Equal(t, base, rootedUploadsPrefixOf(RootedPrefixStoredUnder(base)), "each tree is that of the prefix "+
			"recorded there")
	}
}
