package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRootedNote_NamesTheLocationAsStored pins L2 of the #2139 review. The
// note a reader prints for an upload read under "/p/uploads/" (#2132) named
// the location through path.Dir, which cleans "//", so an upload to
// s3://b//x//y was said to be stored under s3://b//x/y/uploads/<id>/, where
// it isn't. It names the key as stored now.
func TestRootedNote_NamesTheLocationAsStored(t *testing.T) {
	for _, tc := range []struct{ key, stored, url string }{
		{key: "/x/uploads/U/manifest.json.gz", stored: "s3://b//x/uploads/U/", url: "s3://b//x"},
		{key: "/x/y/uploads/U/manifest.encrypted.json.gz", stored: "s3://b//x/y/uploads/U/", url: "s3://b//x/y"},
		{key: "/x//y/uploads/U/manifest.json.gz", stored: "s3://b//x//y/uploads/U/", url: "s3://b//x//y"},
	} {
		note := rootedNote("U", manifest.ManifestSource{Bucket: "b", Key: tc.key, Rooted: true})
		assert.Contains(t, note, "Upload U is stored under "+tc.stored+",", tc.key)
		assert.Contains(t, note, "stored an upload to "+tc.url+":", tc.key)
	}
	assert.Empty(t, rootedNote("U", manifest.ManifestSource{Bucket: "b", Key: "x/uploads/U/manifest.json.gz"}),
		"a manifest read at the current location gets no note")
}
