package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/s3list/s3listtest"
)

// TestStoredUploads_ANameXMLCantCarry pins #2610 in the check delete,
// prune, balance, verify --deep's callers and the sweep make of whether an
// object is in another upload's root (deep_verify.go). Its listing asked for
// the keys as XML 1.0 carries them, through the SDK's decoder (s3listtest),
// so a file of a direct upload named with a control character directly in
// a root it looks at, as files/src/uploads/v1/manifest.\x01, failed it: the
// check failed for every object under that root.
func TestStoredUploads_ANameXMLCantCarry(t *testing.T) {
	srv := s3listtest.NewServer(t, s3listtest.Keys(
		"p/uploads/u/manifest.json.gz",
		"p/uploads/u/files/src/uploads/v1/manifest.\x01",
		"p/uploads/u/files/src/uploads/v1/manifest.json\r",
		"p/uploads/u/files/src/uploads/v1/data",
	), nil)
	root, err := NewStoredUploads(srv.Client(), "bucket").Holding(context.Background(),
		"p/uploads/u/files/src/uploads/v1/data")
	require.NoError(t, err)
	assert.Equal(t, "p/uploads/u/", root, "the root of the upload whose manifest is stored there")
}

// TestListAllManifests_AFileNameXMLCantCarry pins #2610 in the listing of a
// dataset's manifests, which sync makes each cycle, and resume and the
// dashboard make: it lists the whole uploads/ tree, files included, and
// asked for the keys as XML 1.0 carries them. One direct file named with a
// control character failed it, and with it every later cycle of the
// dataset.
func TestListAllManifests_AFileNameXMLCantCarry(t *testing.T) {
	srv := s3listtest.NewServer(t, s3listtest.Keys("p/uploads/u/files/a\x01b", "p/uploads/u/files/Icon\r"), nil)
	ms, err := ListAllManifests(context.Background(), srv.Client(), "bucket", "p")
	require.NoError(t, err)
	assert.Empty(t, ms, "the dataset holds no manifest")
}
