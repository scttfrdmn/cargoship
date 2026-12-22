package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// escRoot2696 is a rooted root whose upload ID segment holds an ESC
// sequence: anyone who may store objects under the prefix can name one so.
const escRoot2696 = "/p/uploads/V\x1b[2J/"

// TestRootedCheck_QuotesEachURL pins the #2696 review's quoting nit. The way
// on from a rooted root that holds another upload's manifest named the root
// and each manifest by URL raw, so a key that holds a control sequence
// reached the terminal as one. Each is quoted now, as the upload IDs were.
func TestRootedCheck_QuotesEachURL(t *testing.T) {
	got := rootedCheck{bucket: "b", root: escRoot2696, others: []rootedOther{
		{key: escRoot2696 + manifest.ManifestFileName, upload: "A"},
		{key: escRoot2696 + manifest.ManifestFileNameGZ, upload: "../x", invalid: true},
	}}.text()
	assert.NotContains(t, got, "\x1b")
	for _, s := range []string{
		`Check whose the objects held under "s3://b//p/uploads/V\x1b[2J/" are`,
		`"s3://b//p/uploads/V\x1b[2J/manifest.json.gz" records the upload ID "../x", which isn't valid`,
		`If "s3://b//p/uploads/V\x1b[2J/manifest.json", of upload "A", isn't a genuine upload's manifest`,
		`move that upload's copy out of "s3://b//p/uploads/V\x1b[2J/" first`,
	} {
		assert.Contains(t, got, s)
	}
}

// TestRootedRootUnclaimed_QuotesEachURL pins the same for why a rooted root
// is held: the manifests of other uploads there, and a listing of it that
// failed.
func TestRootedRootUnclaimed_QuotesEachURL(t *testing.T) {
	other := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "A", Bucket: "b", Prefix: "/p", SourcePath: "/src"}
	data, err := other.ToJSON()
	require.NoError(t, err)
	mkey, held := escRoot2696+manifest.ManifestFileName, escRoot2696+"a.txt"

	t.Run("another upload's manifest there", func(t *testing.T) {
		f := &fakeBuckets{bodies: map[string]map[string][]byte{"b": {mkey: data}}}
		c := rootedRootUnclaimed(context.Background(), f, "b", escRoot2696, []string{held, mkey},
			map[string]rootedListed{held: {size: 1}, mkey: {size: int64(len(data))}}, false, nil)
		assert.NotContains(t, c.why, "\x1b")
		assert.Contains(t, c.why, `("s3://b//p/uploads/V\x1b[2J/manifest.json", of upload "A")`)
	})
	t.Run("a listing of it that failed", func(t *testing.T) {
		f := &fakeBuckets{deniedPrefixes: map[string]bool{"b/" + escRoot2696: true}}
		c := rootedRootUnclaimed(context.Background(), f, "b", escRoot2696, []string{held}, nil, true, nil)
		assert.NotContains(t, c.why, "\x1b")
		assert.Contains(t, c.why, `the listing of "s3://b//p/uploads/V\x1b[2J/" failed`)
	})
}
