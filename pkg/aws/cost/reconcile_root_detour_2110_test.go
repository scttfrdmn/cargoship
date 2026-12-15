package cost

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestManifestOnlyAt pins #2110, item 4: an upload whose manifest alone is
// stored at a location whose prefix cleans to the bucket root is said to
// have its files at the bucket root, which reconcile doesn't count. Any
// other location keeps the reason it had.
func TestManifestOnlyAt(t *testing.T) {
	for _, tc := range []struct {
		key  string
		root bool
	}{
		{key: "s3://b/x/..", root: true},
		{key: "s3://b/.", root: true},
		{key: "s3://b/x/./..", root: true},
		{key: "s3://b"},
		{key: "s3://b/p"},
		{key: "s3://b/x/../y"},
		{key: "s3://b/x//y"},
		{key: "s3://b/.."},
	} {
		why := manifestOnlyAt(tc.key, "V")
		assert.True(t, strings.HasPrefix(why, `its manifest is stored but nothing else is under "uploads/V/": `), why)
		if tc.root {
			assert.Contains(t, why, `stored its files at the bucket root, under "s3://b/uploads/V/"`, tc.key)
			assert.NotContains(t, why, "v0.31.0", tc.key)
			continue
		}
		assert.Contains(t, why, "a direct upload before v0.31.0 stored its files at <prefix>/<path>", tc.key)
	}
}
